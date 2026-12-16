#!/usr/bin/env bash
# Diagnose external-certificate status contention for openshift/router#863.
# The script uses a new namespace and two standalone router deployments. It
# leaves test resources in place so their state can be inspected afterward.
set -Eeuo pipefail
umask 077

IMAGE="quay.io/btofel/router:ocpbugs-77056-290a2b76f-amd64-20261012"
EXPECTED_DIGEST="sha256:2c7d2b406a6abcd91e96fe801c87a3ae31c11d010af7d9f89aba4ced36ad102c"
TEST_NAMESPACE=""
RESULTS_DIR=""
ROUTER_NAME="contention-test"
RESYNC_INTERVAL="30m"
BASELINE_ROUNDS=3
ROUNDS=10
ROTATION_INTERVAL=10
OVERLAP_SECONDS=30
RECOVERY_SECONDS=240
EVENT_RECOVERY_SECONDS=90

usage() {
  cat <<'EOF'
Usage: hack/router-contention-test.sh [options]

Run two routers with the same status name but different canonical hostnames,
rotate an external-certificate Secret, and record Route status changes. The
router image defaults to the exact PR #863 candidate (290a2b76f).

Options:
  --image IMAGE                 Router image for both deployments
  --namespace NAME              New test namespace (default: generated)
  --results-dir DIR             Local results directory (default: generated in /tmp)
  --baseline-rounds N           Secret rotations with the first router only (default: 3)
  --rounds N                    Secret rotations during overlap (default: 10)
  --rotation-interval SECONDS   Delay after each rotation (default: 10)
  --overlap-seconds SECONDS     Delay after second router starts (default: 30)
  --recovery-seconds SECONDS    Passive recovery window after one router stops (default: 240)
  --event-recovery-seconds N    Recovery window after a final Secret update (default: 90)
  --resync-interval DURATION    Route informer resync interval (default: 30m)
  --help                        Show this help

The script creates a Namespace, a Secret, two Routes, a Role/RoleBinding, and
two Deployments in openshift-ingress. It scales down the router that owns the
final status to test recovery. It does not delete any cluster resources.
Use a disposable test cluster with the RouteExternalCertificate feature enabled.
EOF
}

die() {
  printf 'error: %s\n' "$*" >&2
  exit 1
}

require_command() {
  command -v "$1" >/dev/null 2>&1 || die "required command not found: $1"
}

while (($#)); do
  case "$1" in
    --image|--namespace|--results-dir|--baseline-rounds|--rounds|--rotation-interval|--overlap-seconds|--recovery-seconds|--event-recovery-seconds|--resync-interval)
      (($# >= 2)) || die "$1 requires a value"
      case "$1" in
        --image) IMAGE=$2 ;;
        --namespace) TEST_NAMESPACE=$2 ;;
        --results-dir) RESULTS_DIR=$2 ;;
        --baseline-rounds) BASELINE_ROUNDS=$2 ;;
        --rounds) ROUNDS=$2 ;;
        --rotation-interval) ROTATION_INTERVAL=$2 ;;
        --overlap-seconds) OVERLAP_SECONDS=$2 ;;
        --recovery-seconds) RECOVERY_SECONDS=$2 ;;
        --event-recovery-seconds) EVENT_RECOVERY_SECONDS=$2 ;;
        --resync-interval) RESYNC_INTERVAL=$2 ;;
      esac
      shift 2
      ;;
    --help|-h) usage; exit 0 ;;
    *) die "unknown option: $1" ;;
  esac
done

for value in "$BASELINE_ROUNDS" "$ROUNDS" "$ROTATION_INTERVAL" "$OVERLAP_SECONDS" "$RECOVERY_SECONDS" "$EVENT_RECOVERY_SECONDS"; do
  [[ $value =~ ^(0|[1-9][0-9]*)$ ]] || die "counts and intervals must be whole numbers without leading zeros"
done
((ROUNDS > 0 && ROTATION_INTERVAL > 0 && RECOVERY_SECONDS > 0 && EVENT_RECOVERY_SECONDS > 0)) || die "rounds and wait intervals must be positive"
[[ $RESYNC_INTERVAL =~ ^[0-9]+(s|m|h)$ ]] || die "--resync-interval must look like 30m or 1m"
[[ $IMAGE =~ ^[A-Za-z0-9./:_@-]+$ ]] || die "image contains an unexpected character"

RUN_ID="$(date -u +%m%d%H%M%S)-$$"
if [[ -z $TEST_NAMESPACE ]]; then
  TEST_NAMESPACE="router-contention-$RUN_ID"
fi
[[ ${#TEST_NAMESPACE} -le 63 && $TEST_NAMESPACE =~ ^[a-z0-9]([-a-z0-9]*[a-z0-9])?$ ]] || die "invalid namespace name: $TEST_NAMESPACE"

require_command oc
require_command jq
require_command openssl
require_command rg

if [[ -z $RESULTS_DIR ]]; then
  RESULTS_DIR=$(mktemp -d "${TMPDIR:-/tmp}/router-contention-results.XXXXXXXX")
else
  mkdir -p "$RESULTS_DIR"
fi
RESULTS_DIR=$(cd "$RESULTS_DIR" && pwd -P)

DEPLOY_A="router-contention-a-$RUN_ID"
DEPLOY_B="router-contention-b-$RUN_ID"
CANONICAL_A="a.$TEST_NAMESPACE.example.test"
CANONICAL_B="b.$TEST_NAMESPACE.example.test"
ROUTE_NAME="external-cert"
PLAIN_ROUTE_NAME="plain-control"
SECRET_NAME="external-cert"
SERVICE_NAME="contention-backend"
ROUTE_HOST="external.$TEST_NAMESPACE.example.test"
PLAIN_HOST="plain.$TEST_NAMESPACE.example.test"
ROUTER_SA="system:serviceaccount:openshift-ingress:router"
IMPERSONATE_ROUTER=(
  --as="$ROUTER_SA"
  --as-group=system:serviceaccounts
  --as-group=system:serviceaccounts:openshift-ingress
  --as-group=system:authenticated
)
WATCH_FILE="$RESULTS_DIR/route-watch.json"
WATCH_PID=""
KEY_DIR=""

log() {
  printf '%s %s\n' "$(date -u +%FT%TZ)" "$*" | tee -a "$RESULTS_DIR/run.log"
}

# The watch file contains one JSON watch event per Route change. The default
# router may also update its own ingress; the summary filters by ROUTER_NAME.
route_record_filter='
  (.object // .) as $route
  | (($route.status.ingress // [] | map(select(.routerName == $router)) | .[0]) // {}) as $ingress
  | (($ingress.conditions // [] | map(select(.type == "Admitted")) | .[0]) // {}) as $condition
  | {
      event: (.type // ""),
      rv: ($route.metadata.resourceVersion // ""),
      host: ($ingress.host // ""),
      canonical: ($ingress.routerCanonicalHostname // ""),
      admitted: ($condition.status // ""),
      reason: ($condition.reason // "")
    }
'

summarize_watch() {
  [[ -s $WATCH_FILE ]] || return 0
  if ! jq -c --arg router "$ROUTER_NAME" "$route_record_filter" "$WATCH_FILE" >"$RESULTS_DIR/status-timeline.jsonl"; then
    log "Route watch was incomplete; raw events remain in $WATCH_FILE"
    return 0
  fi
  jq -r '[.event, .rv, .host, .canonical, .admitted, .reason] | @tsv' \
    "$RESULTS_DIR/status-timeline.jsonl" >"$RESULTS_DIR/status-timeline.tsv"
  jq -s '
    . as $events
    | {
        watch_events: ($events | length),
        distinct_route_versions: ($events | map(.rv) | unique | length),
        canonical_switches: ([range(1; ($events | length)) as $i
          | select($events[$i - 1].canonical != "" and $events[$i].canonical != "" and
                   $events[$i - 1].canonical != $events[$i].canonical)] | length),
        admitted_flips: ([range(1; ($events | length)) as $i
          | select($events[$i - 1].admitted != "" and $events[$i].admitted != "" and
                   $events[$i - 1].admitted != $events[$i].admitted)] | length),
        observed_canonical_hosts: ($events | map(.canonical) | map(select(. != "")) | unique),
        observed_admission_states: ($events | map(.admitted) | map(select(. != "")) | unique)
      }
  ' "$RESULTS_DIR/status-timeline.jsonl" >"$RESULTS_DIR/summary.json"
}

collect_logs() {
  local label=$1 deployment=$2
  oc -n openshift-ingress logs "deployment/$deployment" --timestamps=true \
    >"$RESULTS_DIR/$label.log" 2>"$RESULTS_DIR/$label.stderr" || true
  printf '%s\t%s\t%s\t%s\t%s\n' \
    "$label" \
    "$(rg -c 'updated route status' "$RESULTS_DIR/$label.log" || printf 0)" \
    "$(rg -c 'skipped update due to another process altering the route' "$RESULTS_DIR/$label.log" || printf 0)" \
    "$(rg -c 'object (has been modified by another writer|is being contended by another writer)' "$RESULTS_DIR/$label.log" || printf 0)" \
    "$(rg -ic 'reload' "$RESULTS_DIR/$label.log" || printf 0)" \
    >>"$RESULTS_DIR/log-counts.tsv"
}

on_exit() {
  local rc=$1
  trap - EXIT
  set +e
  if [[ -n $WATCH_PID ]]; then
    kill "$WATCH_PID" 2>/dev/null
    wait "$WATCH_PID" 2>/dev/null
  fi
  if [[ -n $KEY_DIR ]]; then
    rm -f "$KEY_DIR/tls.crt" "$KEY_DIR/tls.key"
    rmdir "$KEY_DIR" 2>/dev/null
  fi
  summarize_watch
  printf 'Results: %s\n' "$RESULTS_DIR"
  exit "$rc"
}
trap 'on_exit $?' EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

snapshot() {
  local phase=$1 route=$2
  oc -n "$TEST_NAMESPACE" get route "$route" -o json |
    jq -r --arg router "$ROUTER_NAME" --arg phase "$phase" \
      --arg route "$route" --arg time "$(date -u +%FT%TZ)" \
      '(.status.ingress // [] | map(select(.routerName == $router)) | .[0] // {}) as $ingress
       | ($ingress.conditions // [] | map(select(.type == "Admitted")) | .[0] // {}) as $condition
       | [$time, $phase, $route, .metadata.resourceVersion,
          ($ingress.routerCanonicalHostname // ""), ($condition.status // ""),
          ($condition.reason // "")] | @tsv' >>"$RESULTS_DIR/snapshots.tsv"
}

current_canonical() {
  local route=$1
  oc -n "$TEST_NAMESPACE" get route "$route" -o json |
    jq -r --arg router "$ROUTER_NAME" \
      '(.status.ingress // [] | map(select(.routerName == $router)) | .[0].routerCanonicalHostname) // ""'
}

wait_for_canonical() {
  local route=$1 canonical=$2 timeout=$3
  local start now
  start=$(date +%s)
  while :; do
    if oc -n "$TEST_NAMESPACE" get route "$route" -o json 2>/dev/null |
      jq -e --arg router "$ROUTER_NAME" --arg canonical "$canonical" \
        'any(.status.ingress[]?;
          .routerName == $router and .routerCanonicalHostname == $canonical and
          any(.conditions[]?; .type == "Admitted" and .status == "True"))' >/dev/null; then
      now=$(date +%s)
      printf '%s\n' "$((now - start))"
      return 0
    fi
    now=$(date +%s)
    ((now - start < timeout)) || return 1
    sleep 2
  done
}

wait_for_ingress() {
  local route=$1 timeout=$2
  local start now
  start=$(date +%s)
  while :; do
    if oc -n "$TEST_NAMESPACE" get route "$route" -o json 2>/dev/null |
      jq -e --arg router "$ROUTER_NAME" \
        'any(.status.ingress[]?; .routerName == $router)' >/dev/null; then
      now=$(date +%s)
      printf '%s\n' "$((now - start))"
      return 0
    fi
    now=$(date +%s)
    ((now - start < timeout)) || return 1
    sleep 2
  done
}

rotate_secret() {
  local phase=$1 fingerprint
  openssl req -x509 -newkey rsa:2048 -sha256 -nodes -days 2 \
    -subj "/CN=$ROUTE_HOST" -addext "subjectAltName=DNS:$ROUTE_HOST" \
    -keyout "$KEY_DIR/tls.key" -out "$KEY_DIR/tls.crt" \
    >"$RESULTS_DIR/openssl-$phase.log" 2>&1
  fingerprint=$(openssl x509 -in "$KEY_DIR/tls.crt" -noout -fingerprint -sha256)
  oc -n "$TEST_NAMESPACE" create secret tls "$SECRET_NAME" \
    --cert="$KEY_DIR/tls.crt" --key="$KEY_DIR/tls.key" --dry-run=client -o yaml |
    oc apply --server-side --field-manager=router-contention-test -f - >/dev/null
  printf '%s\t%s\t%s\n' "$(date -u +%FT%TZ)" "$phase" "$fingerprint" >>"$RESULTS_DIR/rotations.tsv"
  log "Applied Secret rotation $phase ($fingerprint)"
}

apply_router() {
  local deployment=$1 canonical=$2
  cat <<EOF | oc -n openshift-ingress apply --server-side --field-manager=router-contention-test -f - >/dev/null
apiVersion: apps/v1
kind: Deployment
metadata:
  name: $deployment
  namespace: openshift-ingress
  labels:
    app: $deployment
spec:
  replicas: 1
  selector:
    matchLabels:
      app: $deployment
  template:
    metadata:
      labels:
        app: $deployment
    spec:
      serviceAccountName: router
      terminationGracePeriodSeconds: 10
      nodeSelector:
        kubernetes.io/arch: amd64
      containers:
      - name: router
        image: $IMAGE
        imagePullPolicy: Always
        command: ["/usr/bin/openshift-router"]
        args:
        - "--v=4"
        - "--namespace=$TEST_NAMESPACE"
        - "--name=$ROUTER_NAME"
        - "--router-canonical-hostname=$canonical"
        - "--allow-external-certificates=true"
        - "--update-status=true"
        - "--resync-interval=$RESYNC_INTERVAL"
        securityContext:
          allowPrivilegeEscalation: true
          readOnlyRootFilesystem: false
EOF
  log "Started deployment $deployment, canonical hostname $canonical"
  oc -n openshift-ingress rollout status "deployment/$deployment" --timeout=5m
}

log "PR #863 router contention test"
log "Image: $IMAGE"
log "Namespace: $TEST_NAMESPACE; status router name: $ROUTER_NAME"
log "Canonical hostnames: $CANONICAL_A and $CANONICAL_B"
log "Results: $RESULTS_DIR"

oc whoami >/dev/null || die "oc is not logged in to a cluster"
oc -n openshift-ingress get serviceaccount router >/dev/null || die "openshift-ingress/router service account is missing"
oc get namespace "$TEST_NAMESPACE" >/dev/null 2>&1 && die "namespace $TEST_NAMESPACE already exists; use a fresh name"
oc get nodes -o json | jq -e 'any(.items[]; .metadata.labels["kubernetes.io/arch"] == "amd64")' >/dev/null || die "no amd64 node found for the tagged image"

cat >"$RESULTS_DIR/config.txt" <<EOF
cluster_context=$(oc config current-context)
image=$IMAGE
expected_image_digest=$EXPECTED_DIGEST
namespace=$TEST_NAMESPACE
router_name=$ROUTER_NAME
deployment_a=$DEPLOY_A
deployment_b=$DEPLOY_B
canonical_a=$CANONICAL_A
canonical_b=$CANONICAL_B
resync_interval=$RESYNC_INTERVAL
baseline_rounds=$BASELINE_ROUNDS
rounds=$ROUNDS
rotation_interval_seconds=$ROTATION_INTERVAL
EOF
printf 'time_utc\tphase\troute\tresource_version\tcanonical_hostname\tadmitted\treason\n' >"$RESULTS_DIR/snapshots.tsv"
printf 'time_utc\tphase\tcertificate_fingerprint\n' >"$RESULTS_DIR/rotations.tsv"
printf 'log\tstatus_updates\tstatus_skips\ttracker_contentions\tlines_mentioning_reload\n' >"$RESULTS_DIR/log-counts.tsv"

cat <<EOF | oc apply --server-side --field-manager=router-contention-test -f - >/dev/null
apiVersion: v1
kind: Namespace
metadata:
  name: $TEST_NAMESPACE
  labels:
    app: router-contention-test
EOF

cat <<EOF | oc apply --server-side --field-manager=router-contention-test -f - >/dev/null
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: router-contention-secret-reader
  namespace: $TEST_NAMESPACE
rules:
- apiGroups: [""]
  resources: ["secrets"]
  verbs: ["get", "list", "watch"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: router-contention-secret-reader
  namespace: $TEST_NAMESPACE
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: Role
  name: router-contention-secret-reader
subjects:
- kind: ServiceAccount
  name: router
  namespace: openshift-ingress
EOF

# openshift-ingress has deny-all pod egress. Permit these test routers to reach
# the API server and their scoped backend resources.
cat <<EOF | oc apply --server-side --field-manager=router-contention-test -f - >/dev/null
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: router-contention-$RUN_ID
  namespace: openshift-ingress
spec:
  podSelector:
    matchExpressions:
    - key: app
      operator: In
      values: [$DEPLOY_A, $DEPLOY_B]
  policyTypes: [Egress]
  egress:
  - {}
EOF

for permission in 'get secrets' 'list secrets' 'watch secrets' 'update routes.route.openshift.io' 'create subjectaccessreviews.authorization.k8s.io'; do
  read -r verb resource <<<"$permission"
  if [[ $resource == subjectaccessreviews.authorization.k8s.io ]]; then
    scope_args=()
  elif [[ $resource == routes.route.openshift.io ]]; then
    scope_args=(-n "$TEST_NAMESPACE" --subresource=status)
  else
    scope_args=(-n "$TEST_NAMESPACE")
  fi
  [[ $(oc auth can-i "$verb" "$resource" "${scope_args[@]}" "${IMPERSONATE_ROUTER[@]}") == yes ]] || die "$ROUTER_SA cannot $permission"
done

cat <<EOF | oc apply --server-side --field-manager=router-contention-test -f - >/dev/null
apiVersion: v1
kind: Service
metadata:
  name: $SERVICE_NAME
  namespace: $TEST_NAMESPACE
spec:
  selector:
    app: router-contention-no-backend
  ports:
  - name: http
    port: 8080
    targetPort: 8080
EOF

KEY_DIR=$(mktemp -d "${TMPDIR:-/tmp}/router-contention-cert.XXXXXXXX")
rotate_secret initial

cat <<EOF | oc apply --server-side --field-manager=router-contention-test -f - >/dev/null
apiVersion: route.openshift.io/v1
kind: Route
metadata:
  name: $ROUTE_NAME
  namespace: $TEST_NAMESPACE
spec:
  host: $ROUTE_HOST
  tls:
    termination: edge
    externalCertificate:
      name: $SECRET_NAME
  to:
    kind: Service
    name: $SERVICE_NAME
EOF

oc -n "$TEST_NAMESPACE" get route "$ROUTE_NAME" --watch --output-watch-events -o json \
  >"$WATCH_FILE" 2>"$RESULTS_DIR/route-watch.stderr" &
WATCH_PID=$!
sleep 2
kill -0 "$WATCH_PID" 2>/dev/null || die "Route watch failed; see route-watch.stderr"

apply_router "$DEPLOY_A" "$CANONICAL_A"
if elapsed=$(wait_for_canonical "$ROUTE_NAME" "$CANONICAL_A" 180); then
  log "First router admitted the external-certificate Route in ${elapsed}s"
else
  snapshot first-router-timeout "$ROUTE_NAME"
  collect_logs router-a-startup "$DEPLOY_A"
  die "first router did not admit the external-certificate Route within 180s"
fi
snapshot first-router-admitted "$ROUTE_NAME"

for ((round = 1; round <= BASELINE_ROUNDS; round++)); do
  rotate_secret "baseline-$round"
  sleep "$ROTATION_INTERVAL"
  snapshot "baseline-$round" "$ROUTE_NAME"
done

apply_router "$DEPLOY_B" "$CANONICAL_B"
sleep "$OVERLAP_SECONDS"
snapshot second-router-overlap "$ROUTE_NAME"

for ((round = 1; round <= ROUNDS; round++)); do
  rotate_secret "overlap-$round"
  sleep "$ROTATION_INTERVAL"
  snapshot "overlap-$round" "$ROUTE_NAME"
done

# A new plain Route is a control for the claim that global contention blocks
# its first status write. Its first ingress creation bypasses the gate today.
cat <<EOF | oc apply --server-side --field-manager=router-contention-test -f - >/dev/null
apiVersion: route.openshift.io/v1
kind: Route
metadata:
  name: $PLAIN_ROUTE_NAME
  namespace: $TEST_NAMESPACE
spec:
  host: $PLAIN_HOST
  to:
    kind: Service
    name: $SERVICE_NAME
EOF
if elapsed=$(wait_for_ingress "$PLAIN_ROUTE_NAME" 120); then
  log "Plain control Route acquired an ingress in ${elapsed}s"
else
  log "Plain control Route has no ingress after 120s"
fi
snapshot plain-control-after-contention "$PLAIN_ROUTE_NAME"
snapshot overlap-final "$ROUTE_NAME"

oc -n openshift-ingress get pods -l "app=$DEPLOY_A" -o json >"$RESULTS_DIR/router-a-pod.json"
oc -n openshift-ingress get pods -l "app=$DEPLOY_B" -o json >"$RESULTS_DIR/router-b-pod.json"
collect_logs router-a-overlap "$DEPLOY_A"
collect_logs router-b-overlap "$DEPLOY_B"

for pod_file in "$RESULTS_DIR/router-a-pod.json" "$RESULTS_DIR/router-b-pod.json"; do
  jq -r '.items[] | [.metadata.name, (.status.containerStatuses[]? | .imageID)] | @tsv' "$pod_file" >>"$RESULTS_DIR/image-ids.tsv"
done
if [[ $IMAGE == quay.io/btofel/router:ocpbugs-77056-290a2b76f-amd64-20261012 ]] &&
   ! rg -q "$EXPECTED_DIGEST" "$RESULTS_DIR/image-ids.tsv"; then
  log "Image ID did not show the expected digest; inspect image-ids.tsv"
fi

LAST_CANONICAL=$(current_canonical "$ROUTE_NAME")
case "$LAST_CANONICAL" in
  "$CANONICAL_A") STOP_DEPLOY=$DEPLOY_A; SURVIVE_DEPLOY=$DEPLOY_B; SURVIVE_CANONICAL=$CANONICAL_B ;;
  "$CANONICAL_B") STOP_DEPLOY=$DEPLOY_B; SURVIVE_DEPLOY=$DEPLOY_A; SURVIVE_CANONICAL=$CANONICAL_A ;;
  *) die "unexpected final canonical hostname '$LAST_CANONICAL'; cannot choose which router to stop" ;;
esac
log "Stopping last status owner $STOP_DEPLOY; survivor is $SURVIVE_DEPLOY"
oc -n openshift-ingress scale "deployment/$STOP_DEPLOY" --replicas=0 >/dev/null

stop_start=$(date +%s)
while [[ $(oc -n openshift-ingress get pods -l "app=$STOP_DEPLOY" -o json | jq '.items | length') -gt 0 ]]; do
  (( $(date +%s) - stop_start < 120 )) || die "stopped router pod did not terminate within 120s"
  sleep 2
done

if elapsed=$(wait_for_canonical "$ROUTE_NAME" "$SURVIVE_CANONICAL" "$RECOVERY_SECONDS"); then
  log "External-certificate status passively converged to survivor in ${elapsed}s"
  printf 'passive_recovery_seconds=%s\n' "$elapsed" >>"$RESULTS_DIR/outcome.txt"
else
  log "External-certificate status did not passively converge within ${RECOVERY_SECONDS}s"
  printf 'passive_recovery_seconds=none_within_%s\n' "$RECOVERY_SECONDS" >>"$RESULTS_DIR/outcome.txt"
fi
snapshot passive-recovery-end "$ROUTE_NAME"
snapshot plain-control-recovery-end "$PLAIN_ROUTE_NAME"

rotate_secret recovery-event
if elapsed=$(wait_for_canonical "$ROUTE_NAME" "$SURVIVE_CANONICAL" "$EVENT_RECOVERY_SECONDS"); then
  log "External-certificate status converged after a Secret event in ${elapsed}s"
  printf 'event_recovery_seconds=%s\n' "$elapsed" >>"$RESULTS_DIR/outcome.txt"
else
  log "External-certificate status did not converge after a Secret event within ${EVENT_RECOVERY_SECONDS}s"
  printf 'event_recovery_seconds=none_within_%s\n' "$EVENT_RECOVERY_SECONDS" >>"$RESULTS_DIR/outcome.txt"
fi
snapshot event-recovery-end "$ROUTE_NAME"
snapshot plain-control-final "$PLAIN_ROUTE_NAME"
collect_logs router-survivor-final "$SURVIVE_DEPLOY"
oc -n "$TEST_NAMESPACE" get routes -o json >"$RESULTS_DIR/routes-final.json"
oc -n openshift-ingress get deployments "$DEPLOY_A" "$DEPLOY_B" -o json >"$RESULTS_DIR/deployments-final.json"
log "Test complete; cluster resources remain available for inspection"
