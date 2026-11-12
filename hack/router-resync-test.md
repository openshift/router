# PR 881 route resync comparison

`router-resync-test.py` prepares and runs a comparison on a stock OCP **4.22.17**
cluster using kubeadmin/cluster-admin access. It uses Python 3.8 or newer and
`oc`; inline and external certificate workloads also require `openssl`.
The harness has 76 offline Python tests plus Go observer tests. A 20-route plain comparison completed on OCP
4.22.17 with 15-second diagnostic resyncs: both images completed two observed
cycles, kept the quiet window free of reloads and bulk Route version changes,
and passed hostname and endpoint-configuration probes. Scale measurements at the
default interval remain separate from this smoke result.

Each invocation compares two images sequentially for one route count and one
workload type. Both standalone routers use the existing
`openshift-ingress/router` service account, the same node, one replica, and the
same resource requests/limits. Each image receives a fresh workload namespace.
No operators are scaled, and the managed `router-default` Deployment is not
changed. The existing default router will also observe and admit the test routes;
its background resource use remains part of this shared test-cluster environment.

## Images

Use images built from PR 881's base commit and head commit with the same build
recipe and HAProxy base image. Pass immutable digest references when available.
`--baseline-source` and `--candidate-source` record the build source; pod
`imageID` values record the digests actually pulled. Source identifiers supplied
on the command line are provenance notes, not independent verification of image
contents. The harness also saves the image and configuration of the factory
cluster's managed router before and after testing.

Using the stock 4.22.17 router image as the baseline is useful as an additional
release comparison. It does not isolate PR 881, because unrelated branch and
dependency changes may be present in the candidate. The script does not build,
push, or replace any images itself.

The prepared image pair is recorded in `hack/router-resync-images.json`, including
the immutable registry digests, source commits, compiler settings, and smoke
checks. Both images were verified as anonymously pullable from `quay.io/btofel/router`.
They share the pinned runtime from the earlier #863 scale-test image, with
HAProxy 2.8.5; the stock 4.22.17 runtime requires registry access that was not
available during preparation. This pair compares the PR's Go code changes on
that shared runtime. It is not an exact reproduction of the stock payload image.

## Prepare manifests without a cluster

Use an empty results directory. `render` never calls `oc`.

```sh
python3 hack/router-resync-test.py render \
  --baseline-image quay.io/YOUR_ACCOUNT/router@sha256:BASE_DIGEST \
  --candidate-image quay.io/YOUR_ACCOUNT/router@sha256:HEAD_DIGEST \
  --mode plain --count 2000 \
  --results-dir /tmp/router-resync-plain-2000-manifests
```

Each arm has a router manifest and workload batches of at most 100 objects.
Review `run.json`, `baseline/router.json`, and `candidate/router.json`.
`run` renders its own manifests into a new empty directory; it does not consume
or overwrite a previously rendered run.

## Run the comparison

Use the explicitly named kubeadmin context for every command. Shell variables
below are examples to fill in after the cluster and images are available.

```sh
TEST_CONTEXT='YOUR_KUBEADMIN_CONTEXT'
BASE_IMAGE='quay.io/btofel/router@sha256:4ff817c3fa499b5a328a3275674f79ed5f8e4dc027c5c85ebfa1619c2dd47d2f'
HEAD_IMAGE='quay.io/btofel/router@sha256:ee29d4cf891fec0a1f43156cd5d6a6a67de7f53d36b51cce538572f5de438614'

python3 hack/router-resync-test.py run \
  --context "$TEST_CONTEXT" \
  --baseline-image "$BASE_IMAGE" \
  --candidate-image "$HEAD_IMAGE" \
  --baseline-source 498558a02b2a43dc19eca7ba3526048d42f895c9 \
  --candidate-source d1d70aa9de7c1a6d095da5db16edfdfd67bd1e08 \
  --mode plain --count 2000 \
  --results-dir /tmp/router-resync-plain-2000
```

Start with plain routes at 2,000 and 10,000. Repeat the same commands using
`--mode inline` and `--mode external` in fresh result directories to separate
general route processing, TLS validation, and external Secret overhead.
External mode uses distinct Secrets with namespace-wide Secret RBAC, matching
the unrestricted informer topology of the earlier scale test. Certificates
contain the same RSA-2048 keypair across both arms and all routes, so the test
varies Secret cardinality without introducing certificate-content differences.
It does not cover restricted per-Secret informer RBAC, deletion or revocation.
Generated certificates include wildcard subject names for both workload namespaces.
External setup creates all Secrets before any Routes, with a phase barrier for
the API admission cache; bounded workers apply independent batches within a phase.

The externalCertificate API field must already be enabled on the cluster.
The script verifies this with a server-side dry run and fails with the API
error if unavailable. It never changes the cluster FeatureGate configuration.
Plain and inline workloads do not need this field.

The default measurement lasts through **two observed 30-minute Route informer
resyncs plus a 60-second tail** per image. Initial ticks can precede informer
handler eligibility, so allow roughly two to three hours for the pair after
setup. Reflection logs identify resync starts using `--vmodule=reflector=4`;
per-route debug logging stays off. The harness fails if markers cannot be
identified, rather than assuming elapsed time proves a resync happened.
When client-go gives multiple reflectors the same log name, only complete
groups with one marker per active reflector count as a cycle. Partial initial
groups are skipped, and differing periods under one name are rejected as
ambiguous. This avoids counting Service and EndpointSlice markers as additional
Route cycles.
Metrics must bracket the entire group within the greater of ten seconds or
three sample intervals. A marker inside a larger collection gap is excluded and
recorded in `resync-observation-gaps.jsonl`. One additional interval is allowed
to replace an excluded group; sustained missing coverage still times out.
Markers establish that replay started; they do not prove every downstream
handler finished at the marker timestamp.

The first observed cycle is quiet. After its tail, the harness changes a
separate plain probe Route's hostname and a probe EndpointSlice every 30 seconds.
The second cycle therefore measures responsiveness while replaying routes.
Probe changes intentionally cause status writes and HAProxy reloads; their
measurements are separated from the first quiet window. `--probe-interval 0`
disables them for a fully quiet run. `--cycles 1 --probe-interval 0` is useful
for a shorter quiet-only run.

For a faster diagnostic comparison, use `--resync-seconds 60 --cycles 3
--sample-seconds 1 --tail-seconds 10 --probe-at-resync --probe-interval 1`.
The first complete observed refresh remains unchanged. Later changes are
scheduled at the next refresh predicted from a complete group's first marker.
`probe-schedule.jsonl` records predictions; `probes.jsonl` records actual patch
send/acknowledgement times. Inspect their offsets from the actual markers:
scheduling near a start does not itself prove overlap with downstream work.
A delayed probe can miss the following target; no change is silently backdated.

In external mode this option also rotates the first route's Secret between two
certificates. It checks the public certificate in the generated PEM and the
exact public certificate served by HAProxy for that route's SNI over a temporary
local port forward. Private keys are never read back from the router or printed.
Certificate failures and transport loss are recorded separately from the plain
route probe. These are TLS handshakes, not backend HTTP requests or a full
certificate lifecycle/RBAC test. Changing the refresh interval also changes
the router's status-contention tracker timeout, so accelerated results must
remain separate from evidence collected at the production default interval.

Probes run one at a time in a background worker, so a delayed status update does
not block metrics or resync observation. Status and configuration convergence are
observed independently. A stage that exceeds `--probe-timeout` is recorded as a
failed stage with an unknown latency and the timeout bound, and the current probe
Route is retained in its result. Such failures remain findings; completed
collection coverage does not imply that every probe passed. Transient connection
errors in probe reads and idempotent patches get at most three attempts, with
each failure recorded in `transport_errors`. Exhausted transport attempts mark
the affected probe stages unknown rather than ending metrics collection;
authorization and other permanent API errors still stop collection. Transport
failures are distinct from router convergence timeouts, and retried timings
include connection delay. The summary reports failed probe counts separately
from maximum successfully observed latency. Metrics requests use a five-second
timeout so a stalled connection can be replaced without a thirty-second wait.
An active forward is replaced after three consecutive request timeouts, avoiding
reconnection churn during a short stall. The overall observation deadline still
applies when metrics remain unavailable; absent samples cannot imply coverage.

Other controls:

- `--order candidate,baseline` reverses the order for a repeat to check warm-cache
  and cluster-drift effects.
- `--node HOSTNAME` selects the worker. Otherwise preflight chooses one ready,
  schedulable, untainted node, preferring workers, and pins both arms to it.
- `--cpu-request`, `--cpu-limit`, `--memory-request`, and `--memory-limit` control
  identical pod resources. Defaults are 500m/2 CPU and 512Mi/2Gi memory.
- `--sample-seconds 1` gives finer CPU/GC sampling than the default five seconds.
- `--apply-workers 4` creates independent workload batches concurrently after
  the setup batch completes. The default is one worker. Both images use the
  same setting; creation finishes before their measurement windows start.
- `--resync-seconds 60` can exercise harness plumbing quickly, using, for example,
  `--count 20 --settle-seconds 5 --tail-seconds 10 --probe-interval 5`.
  Shortening resync also changes contention-tracker timing. Such runs are
  diagnostic and do not verify behavior at the default 30 minutes.

## Evidence and interpretation

`summary.json` combines both arms. Rebuild it, including after an interrupted run:

```sh
python3 hack/router-resync-test.py summarize \
  --results-dir /tmp/router-resync-plain-2000
```

Artifacts include:

- `progress.json` in each arm, recording workload creation, admission progress,
  and observation coverage. For multi-hour runs, use a persistent results
  directory outside `/tmp` and keep the machine running through collection.
- Cluster version, FeatureGates, node configuration, image digests, pod state,
  and supplied source identifiers.
- Startup wall time including scheduling/pull, container-start-to-readiness time,
  and cumulative router CPU before observation. Readiness can precede completion
  of synthetic startup replay; cumulative CPU includes startup, replay, admission
  feedback, and settling. These are not an isolated replay benchmark.
- Timestamped Go process CPU, resident memory, GC counts/pause time, config-write
  and reload metrics in `samples.jsonl`. The summary's CPU peak is an interval
  average at the sampling resolution, and refers to the Go router process,
  excluding separate HAProxy processes. It does not prove that short spikes
  were absent. Cgroup v2 `cpu.stat` snapshots separately record container CPU
  usage and throttling across the quiet window when the node exposes them;
  unavailable data remains unknown rather than zero.
  Both routers limit per-backend HAProxy exporter series to the current-sessions
  column (`ROUTER_METRICS_HAPROXY_EXPORTED=4`), keeping frequent Go/process
  measurements from primarily benchmarking serialization of full HAProxy metrics.
- Client API request counters if the image exports them. Missing counters are
  reported as `null`, not zero API traffic. Establishing API traffic beyond those
  counters requires separate cluster audit/monitoring analysis.
- Bulk Route snapshots and a Route watch, excluding the changing probe.
  ResourceVersion changes show API object changes by any writer; they are not
  attributed solely to the test router. Watch stderr must be checked if inspecting
  the raw event stream, even when before/after snapshots are present.
- Quiet-window reload deltas and bulk Route version changes. For an admitted,
  stable workload, expect no extra reloads or status churn during a quiet resync.
  The script reports these observations; it does not silently choose a CPU or
  latency regression threshold or declare performance acceptable.
- Probe status, route-map, and endpoint-config propagation timings in
  `probes.jsonl`. These include `oc` request/polling overhead. Probe backends use
  documentation-only IP addresses; the check verifies persisted HAProxy
  configuration, not live HTTP availability or a successful HAProxy reload.
  Join probe `started_epoch` with resync epochs and metric timestamps to examine
  changes around the second resync, rather than relying only on maximum latency.

Require `coverage.completed: true` for both arms and the expected resync markers
before interpreting a comparison. A successful process exit means data collection
completed and all bulk routes remained admitted at the final snapshot. It does
not certify PR correctness or acceptable performance. Compare time series around
resync, repeat suspicious differences in reverse order, and inspect reload failures,
Route events, pod restarts, node load, and CPU limits before attributing a result.

Observer streams can end normally when the API server closes a watch. The
harness reconnects them with a bounded retry rate and records each event in
`stream-restarts.jsonl`. Log reconnection resumes from the last timestamp;
duplicate lines at that boundary do not count as extra resyncs. Route watch
reconnection can have a gap, so before/after resource versions remain the check
for unchanged bulk objects. Metrics transport gaps are separately recorded in
`metric-gaps.jsonl`; sampled peaks spanning a gap are lower-resolution evidence.
Port-forward startup failures are detected when the replacement process exits,
or after its startup deadline. They are recorded in
`stream-startup-failures.jsonl` and retried within the same bound of three
reconnections per minute. A previous process's listening line cannot satisfy
the new process's readiness check.

## Cleanup and interruption

Completed arms are deleted before the next image runs. Local manifests and
evidence remain. On failure or interruption, the current test resources remain
for inspection and the failure is recorded. Local log/watch/port-forward processes
are stopped on normal exit, Ctrl-C, and SIGTERM. SIGKILL cannot run cleanup.

```sh
python3 hack/router-resync-test.py cleanup \
  --context "$TEST_CONTEXT" \
  --results-dir /tmp/router-resync-plain-2000
```

Cleanup verifies the API server URL against the recorded run and checks ownership
labels before deleting each named test Deployment, NetworkPolicy, and Namespace.
It never deletes by an unconstrained selector. Results directories use private
permissions and contain synthetic TLS private keys in certificate modes.

To resume an interrupted measurement on the same cluster, preserve the old
directory and choose a new empty result directory:

```sh
python3 hack/router-resync-test.py resume \
  --context "$TEST_CONTEXT" \
  --from-results /path/to/interrupted-run \
  --results-dir /path/to/resumed-run
```

Resume checks the API server identity, ownership, pod UID, and restart count.
An unfinished arm with its original pod resumes without redeploying it, using
a fresh observation window. Original startup records are retained as historical
data; pre-observation cumulative CPU for a resumed process is not a new startup
measurement. Completed arm data is copied and reused, and unstarted arms are
created normally. Both the source and new harness hashes are recorded. Source
artifacts and prior incomplete measurements remain untouched.

Add `--reuse-quiet-window` when the interrupted arm already finished its first
quiet cycle and tail. Resume requires a complete reflector group, metrics on
both sides of that group, complete bulk admission snapshots, and the original
pod UID with zero restarts. It copies only the completed quiet samples and
snapshots, records the collection gap, and waits for the remaining newly
observed cycle while running probes. Resyncs that occurred during the gap do
not count. The original interrupted probe results remain in the source
directory and must still be included when reporting failures. A fresh candidate
arm receives the same probe collector. Quiet-window reuse changes neither
image, router configuration, nor workload ownership.
Probe host sequences continue from the live Route and endpoint changes toggle
the live address, so the first resumed probe still performs real mutations.

## Local checks

```sh
python3 -m unittest discover -s hack -p test_router_resync.py -v
python3 -m py_compile hack/router-resync-test.py hack/test_router_resync.py
```

## Autonomous in-cluster execution

`router-resync-server.py` runs the complete suite inside a Kubernetes Job.
`router-resync-job.py` renders its Namespace, ServiceAccount, temporary
administrative binding, results PVC, plan ConfigMap and non-retrying Job. The
coordinator runs on a different worker from the measured router. It generates
all manifests and synthetic certificates, applies resources, schedules API
changes, samples metrics and collects evidence without an external driver.
The local machine only submits the Job, reads its status and retrieves evidence.

Build Linux controller images with Python, the official `oc` client, these
scripts and the static `hack/resync-agent` utility. Derive each measured router
image by copying that same utility into the existing immutable image; do not
rebuild the router. Record both base/derived digests and verify the original
router executable's SHA256 is unchanged. The utility supervises that executable
in the same container and exposes boolean checks of three fixed generated files
on port 8181. It returns no file contents or private-key material. Its CPU use
is recorded separately; container CPU accounting includes its overhead.

The Job uses the internal Kubernetes API with its rotating ServiceAccount token.
`--cluster-observer` requires an in-cluster environment. It samples the original
router's metrics directly on its Pod IP, checks files through the utility, and
performs TLS handshakes directly to the router's Pod IP with the Route SNI.
There are no measurement-time `oc exec` calls or port forwards. Log/watch
streams also originate inside the Job. Results include `execution.json` with
the endpoints, API server, Job hostname and original router executable hash.

The plan lists each workload, count and interval explicitly. Accelerated
one-minute refreshes are diagnostic: they also shorten status-contention expiry
and do not replace evidence at the default thirty-minute interval. A refresh
log marker proves event enqueueing, not completion of pending handlers. Keep
startup/catch-up work separate from claims about steady processing cost.

The PVC survives Job exit; download it into persistent private storage before
the development cluster expires. Remove the temporary administrative binding
and control namespace only after verifying the server identity, resource
ownership and saved evidence. A failed Job is not retried automatically and
does not erase its evidence. Resume only unfinished work with the existing
server/pod-identity/ownership guards.

To recover a failed server coordinator, submit a fresh, non-retrying Job with
`RESYNC_RESULTS` set to a new directory on the same PVC and a plan containing
only unfinished comparisons. `RESYNC_RESUME_FROM` selects the first interrupted
comparison. The coordinator requires a failed previous server state and matching
workload/images, then invokes the harness's guarded resume with completed-window
reuse. It does not restart the router or repeat completed smoke comparisons.
After all required refresh groups are observed, no new probe is scheduled during
the final observation tail. A pending probe cannot move that tail to later groups.

A plan may specify `wait_for_job` with its predecessor's `name`, `namespace` and
`uid`. The new coordinator waits inside the cluster, checks ownership and exact
identity, and starts no router until that Job succeeds and all standalone router
pods are gone. A failed predecessor blocks the new comparison. Stage-specific
`cycles`, `sample_seconds`, `settle_seconds`, `tail_seconds` and `probe_timeout`
allow a fresh default-interval comparison to follow accelerated diagnostics.
The interval is never changed on a running router, and shortened cycles are
never relabeled as default-interval evidence.

For repeated metrics on unchanged workloads, set the stage's `probe_interval`
to zero and `probe_at_resync` to false. Every observed cycle then remains free
of deliberate edits; summaries include the entire completed observation rather
than only its first cycle. Keep certificate rotation and route/backend mutation
checks in a separate functional stage so their work does not inflate the
unchanged-rule measurements.

Startup uses the explicit `--startup-timeout` budget. The test Deployment gets
a longer progress deadline so Kubernetes does not abort a still-starting router
after its default ten minutes. A guarded resume can recover its original pod
identity from `pods-failure.json`, wait for that same pod to become Ready and
start a new observation without replacing it. Historical startup cost remains
unknown when collection stopped before readiness.
