# Handoff: OCPBUGS-77056 (async external cert validation) — PR #828, branch `OCPBUGS-77056-async-sar-resurrect-v3`

Written because the session that did this work is running low on context. Read this
fully before doing anything else — it captures hard-won findings, including two
separate false-confidence episodes from local testing that did not hold up in
production CI. Don't repeat the "fix locally, get 100% clean, push, discover it's
still broken" cycle a third time without reading the "Methodology lesson" section.

## Where things stand right now

- PR: https://github.com/openshift/router/pull/828
- Branch: `OCPBUGS-77056-async-sar-resurrect-v3`, HEAD = `a15ee847`, already pushed.
- `/hold` is on the PR (added by reviewer @neisw after finding a real regression —
  see below). Do not merge until the residual issue below is understood/resolved
  and the hold is explicitly lifted by a maintainer.
- Standard CI (`ci/prow/unit`, `verify`, `verify-deps`, `e2e-*`, etc.): all green.
- Local dev cluster used throughout this investigation has expired (12h lifetime).
  A fresh one will be needed to continue local repro work.

### Two bugs found and fixed in this branch (both root-caused, both believed fixed)

1. **SARCompleted re-admission race on secret deletion** (commit `f856ca48`).
   Root cause: commit `ad278bbf` (mine, earlier in this saga) replaced a
   `deletedSecrets`-based guard on the SARCompleted status write with a simpler
   `registered` flag, intending only to stop a re-validation feedback loop. But
   `registered` is also true on a legitimate first-time `watch.Added`
   registration — so if that registration is still in flight (running on the
   router's main control loop) when the secret informer's `DeleteFunc` fires
   (on its own goroutine) and rejects the route, the in-flight registration's
   later SARCompleted write silently re-admits a route whose secret is already
   gone. This is literally the original v2 bug the `deletedSecrets` guard was
   written to prevent.
   - Fix: restored the `deletedSecrets` check alongside `registered`.
   - Validated: **0 bounce-backs in 630+ local repro checks** across two image
     builds, using `secret-delete-repro.sh` (see below). This one appears solid.
   - Unit test: `TestInFlightRegistrationDoesNotReAdmitDeletedSecretRoute` in
     `route_secret_manager_test.go` — fails on unfixed code, passes fixed.

2. **Stale-cert overwrite race on secret update** (commits `b0361b8a`, then
   `a15ee847` after a locking-scope correction). Root cause: two code paths can
   write fresh cert content for the same route to the plugin chain on different
   goroutines — `HandleRoute`'s periodic re-validation (fires on any route
   `Modified` event, including incidental churn) and `UpdateFunc`'s
   secret-triggered refresh. Both call `validate()` + `populateRouteTLSFromSecret()`
   + propagate to `templateRouter`, which does a plain last-writer-wins map
   update with no concept of which write is newer. If the periodic path started
   with a since-superseded secret and is slower to complete (real API latency)
   than a concurrent secret-triggered refresh, it can finish second and
   silently overwrite the fresh cert with stale content.
   - Fix: `b0361b8a` made `UpdateFunc` do validate+populate+propagate
     synchronously instead of relying on an indirect self-observed-watch round
     trip. `a15ee847` added a per-route lock (`routeLocks` field on
     `RouteSecretManager`) held across only the read-then-propagate sequence
     (`populateRouteTLSFromSecret` through the plugin-chain call) in both
     paths — deliberately excluding `validate()`'s SAR checks from the lock,
     because an earlier version that locked the *whole* `HandleRoute` call was
     a severe performance regression under injected latency (turned routine
     admission into a multi-minute pileup; see git history / commit message on
     `a15ee847` for the full reasoning).
   - **This is the one still causing trouble in production. See below.**

## THE OPEN PROBLEM: residual "secret is updated then also routes are reachable" failures

This is the actual RouteExternalCertificate E2E test in origin:
`test/extended/router/external_certificate.go`, the "and the secret is updated"
→ "then also routes are reachable" spec. It updates a secret shared by 6 routes,
then immediately polls with the new root CA. Failure signature is always the
same: `tls: failed to verify certificate: x509: certificate signed by unknown
authority ... ECDSA verification failure ... RouteExternalCertificate Root CA`,
persisting for the full ~3m16s poll window on (at least) `route-0`, then timeout.

### Real CI results, with commit `a15ee847` (the fully-fixed, currently-pushed code)

- First `/payload-aggregate ... 10`: **2 passed, 8 failed (80%)**. Worse than the
  pre-fix baseline (38%). This is what triggered alarm.
- Second `/payload-aggregate ... 20`: the aggregator tool itself crashed
  (`panic: runtime error: index out of range [20] with length 13` in
  `weeklyAverageFromTenDays.CheckFailed` — that function is hardcoded around a
  10-sample baseline; **do not request 20 for this job again, it breaks the
  tool, use 10**). Manually tallying the 20 individual job runs instead (bypass
  the crashed aggregator by pulling each job run's own junit/e2e.log):
  **12 clean, 3 failed on this specific test (15%), 5 failed on other things.**
  Of those 5: 2 were the long-standing pre-existing unrelated flakes we've seen
  throughout this whole saga (`cluster-config-operator` health/metrics, CCO STS
  flow, UDN NetworkSegmentation, `oc extract` rhel8/9 test — none router-related,
  consistently present across nearly every aggregate run in this PR's history,
  not caused by us). The other 3 were *other* router tests (http2, "no access
  to update status", "overlapping route configurations", "weighted services",
  "reencrypt") that are **confirmed pre-existing baseline flakiness, unrelated
  to this PR** — verified via the `chai_ocp_ai_helpdesk` MCP tool's `ask_persona`
  (see "New tool discovered" below): http2 has a tracked bug
  (OCPBUGS-97822, a DNS-propagation race in the *test*, already fixed in origin,
  landing in 5.0 nightlies) and fails ~4.6% of the time in this exact job
  regardless of any PR; the other three are 99.6-100% pass rate baseline noise.

- **Net signal: ~15-33% residual failure rate on the specific target test,
  across two batches (10-run: 80%, 20-run: 15%) that disagree with each other
  by a lot.** That batch-to-batch inconsistency is itself a clue (see below).

### Methodology lesson — READ THIS BEFORE TRUSTING LOCAL REPRO RESULTS AGAIN

Local repro (via `tc netem` injecting fixed 1s±300ms delay / 10% loss / 2% dup
into the router pod's connection to the API server, isolated on an otherwise
idle single-tenant dev cluster) has been run against this exact scenario THREE
times across this saga, and its predictions have **not matched production
twice in a row**:

1. Pre-fix baseline: local repro showed ~38% failure. Roughly matched initial
   production observations. This gave false confidence the repro technique
   itself was sound.
2. After `b0361b8a` alone (synchronous refresh, no locking yet): local repro
   showed **0.8%** failure (357/360 clean). Production showed **40-50%**
   failure. First false negative.
3. After `a15ee847` (added per-route locking): local repro showed **0%**
   failure — 180/180 clean on the update scenario, 48/48 clean (0 bounce-backs)
   on the delete scenario, using a corrected test harness (see "Harness bugs
   found and fixed" below). Production showed 80% then 15% failure across two
   batches. Second false negative, and the two production batches don't even
   agree with each other.

**Conclusion: the fixed-parameter, single-tenant, isolated netem injection
technique reliably reproduces the *original* bug's severity, but does not
capture whatever is actually driving the *residual* race in real production
HyperShift CI.** 
maybe real network conditions
between a HyperShift hosted control plane and its data plane that are burstier
or occasionally much worse than a smooth injected profile, since HyperShift
hosted clusters share underlying management-cluster infrastructure with many
other tenants in ways a single dev cluster can't replicate.

### Theories not yet tried (from the pre-handoff discussion, in case useful)

At the point this handoff was written, we'd identified three theories for
closing this race, implemented and validated (locally, with the above caveat)
Theory A. Theory A alone was reasoned to be logically sufficient *for the
specific two-path race identified* — but production disagrees, meaning either
there's a third contributing path/goroutine we haven't identified, or the
production environment's scale exposes something our narrow local model
doesn't. Worth revisiting:

- **Theory B (not implemented): monotonic staleness guard in `templateRouter`.**
  Thread the secret's `resourceVersion` (or a monotonic counter bumped each
  time `populateRouteTLSFromSecret` runs) through to `AddRoute`, and reject an
  update whose version is older than what's already recorded for that route.
  This is a general defense against *any* reordering bug reaching
  `templateRouter`, not just the one specific path we serialized — if there's
  a third writer we haven't found, this would still catch it. Given Theory A
  alone hasn't closed the gap in production, this is probably worth doing now
  rather than treating it as optional insurance.
- **Theory C (not implemented): stop the periodic re-validation branch from
  calling `populateRouteTLSFromSecret` at all**, relying solely on the
  secret-triggered `UpdateFunc` path for cert refresh. Riskier (that branch
  exists as a safety net for informer-resync edge cases), but worth
  reconsidering if B doesn't close it either — it would eliminate the second
  writer entirely rather than just making both writers safe to interleave.
- Worth also considering: is there a **third path** neither A, B, nor C would
  address? E.g., does `validateAndRegister`'s `RegisterRoute` call, or
  something in `SharedSecretManager`'s informer lifecycle, have its own
  independent write path to cert content under real concurrent load that
  wasn't visible at our local repro's small scale? Not yet investigated.

## Tooling built during this investigation (all in `/Users/btofel/workspace/router-cert-repro/`, untracked, not part of the PR)

- `gen-ecdsa-cert.go` — standalone port of origin's `certgen.GenerateKeyPair`
  (ECDSA P-256 root CA + leaf cert), used so locally-generated certs exactly
  match what the real E2E test generates. Usage:
  `go run gen-ecdsa-cert.go <outdir> <cn> <host1> [host2 ...]`.
- `cert-update-repro.sh <namespace-suffix> [iterations] [poll-timeout-seconds]`
  — reproduces "secret is updated then also routes are reachable": 6 routes
  share 1 secret (matches origin's `numRoutes=6`), RBAC scoped to that secret
  name (exercises the per-secret-informer / RBAC-restricted code path),
  repeatedly replaces the secret and polls all 6 routes with the new root CA.
  Default poll timeout should match the real test's ~180s.
- `secret-delete-repro.sh <namespace-suffix> [iterations] [check-window-seconds]`
  — reproduces "secret is deleted then routes are not reachable": creates a
  fresh secret + 6 routes + RBAC every iteration (**unique names per
  iteration** — see harness bugs below), deletes the secret immediately, then
  watches for two outcomes: never rejected, or rejected-then-**bounced back to
  True** (the specific symptom of bug #1 above). Reasonable defaults:
  8-15 iterations, 90s check window, single namespace (see below on why).
- `run-concurrent-repro.sh` — orchestrator that builds+pushes the router image
  from the current branch tip via `hack/Makefile.debug`, patches
  `router-default`, and launches multiple `cert-update-repro.sh` instances in
  parallel. Was mostly superseded by manually building/pushing/deploying and
  running the repro scripts directly with `run_in_background`, but still
  useful as a reference for the image build/deploy sequence.

### Harness bugs found and fixed along the way (useful if you touch these scripts again)

- **bash 3.2 compatibility**: macOS ships bash 3.2 by default (`declare -A`
  associative arrays don't exist). `secret-delete-repro.sh` originally used
  them and silently produced zero valid data. Fixed by tracking state as
  space-separated string lists instead. If you add new bash scripts, assume
  bash 3.2, not 4+.
- **Reused object names across iterations cause a false signal.**
  `secret-delete-repro.sh` originally reused `route-0`..`route-5` /
  `my-tls-secret` across all iterations in a namespace. This is NOT what the
  real E2E test does (fresh names every spec) and triggers client-go
  workqueue rate-limiting/backoff on the repeatedly-deleted-and-recreated
  keys, which looks exactly like a processing backlog but is a test artifact.
  Fixed by suffixing every object name (`route-0-iter3`, `my-tls-secret-iter3`,
  RBAC object names too) with the iteration number.
- **RBAC cleanup timing**: an attempt to clean up each iteration's
  Role/RoleBinding at the end of its check window caused a *real* but
  self-inflicted `Forbidden` rejection, because under injected latency the
  router can lag minutes behind route creation — by the time it finally
  processes an iteration's routes, that iteration's RBAC was already deleted.
  Fixed by not cleaning up RBAC at all (cheap, harmless to leave for a
  short-lived test namespace that gets torn down entirely afterward).
- **"Poisoned pod" effect**: after the RBAC-cleanup bug caused a burst of
  Forbidden-error/retry churn, the *same* router pod continued showing
  degraded throughput (~5 minute lag for even a single fresh namespace's 6
  routes) on a supposedly-unrelated subsequent test run. Deleting the pod
  (forcing a fresh one, then re-applying the `tc netem` injection to the new
  pod) immediately resolved it — 100% correctly-rejected on the very next run.
  If a repro run's numbers look inexplicably bad, suspect the pod's
  accumulated state before suspecting the code; get a fresh pod and retry
  before concluding anything.
- **Kubeconfig corruption from concurrent `oc` processes**: running many
  parallel `oc` invocations from repro scripts at the same time as a fresh
  `oc login` (e.g., right after spinning up a new dev cluster) can corrupt
  `~/.kube/config` (a torn write — saw `contexts: null`, `users: null`, and a
  duplicated/truncated tail). Fix is simple: back up the file, then just
  re-run `oc login` once nothing else is concurrently touching the file. Avoid
  launching heavy parallel `oc` load immediately after a fresh login.
- **`oc project <ns>` / `oc new-project` changes the *persistent* kubeconfig
  context**, which then breaks unrelated commands (e.g., `oc debug node/...`)
  run later in the same shell if that namespace has since been deleted. Reset
  with `oc project default` after repro runs, or better, avoid scripts that
  call `oc project`/`oc new-project` in a shared interactive shell — prefer
  explicit `-n <ns>` everywhere.
- **Even a single, non-parallel namespace's fresh route creation can take
  minutes to be admitted** under this injected latency profile when the
  router pod is otherwise idle-but-recently-stressed. Don't assume a "clean"
  single-namespace run will be fast; give it a generous check window (90s+)
  before concluding "never rejected" is a real problem versus just slow.

### Local cluster repro procedure (for whenever a fresh dev cluster is available)

1. Confirm `RouteExternalCertificate` feature gate status — as of 4.19-4.22 it
   is enabled in the `Default` feature set (verified directly against each
   release branch's `features/features.go` in the `api` repo checked out at
   `/Users/btofel/workspace/api`), so **no featuregate patch is needed** on any
   currently-relevant OCP version. Don't skip verifying this on whatever
   version the next dev cluster actually is, though — this has been a point of
   real back-and-forth confusion in this saga (see conversation history: a
   stale `api` checkout gave a wrong answer once already).
2. Build+push image: `make -f hack/Makefile.debug new-openshift-router-image
   REGISTRY=quay.io IMAGE=btofel/router TAG=<tag> GOARCH=amd64` then
   `make -f hack/Makefile.debug push ...`.
3. Scale down `cluster-version-operator` and `ingress-operator` (else they'll
   revert the image), patch `router-default` to the new image, scale to 1
   replica for controlled single-pod testing.
4. Apply `tc netem` scoped to the API server's ClusterIP (`172.30.0.1/32`) via
   `oc debug node/<node> -- chroot /host` + `nsenter -t <container-pid> -n`:
   ```
   tc qdisc add dev eth0 root handle 1: prio bands 4 priomap 1 2 2 2 1 2 0 0 1 1 1 1 1 1 1 1
   tc qdisc add dev eth0 parent 1:4 handle 40: netem delay 1s 300ms loss 10% duplicate 2%
   tc filter add dev eth0 parent 1:0 protocol ip prio 1 u32 match ip dst 172.30.0.1/32 flowid 1:4
   ```
   Get the container's PID via `crictl ps --name router -q` then
   `crictl inspect --output go-template --template '{{.info.pid}}' <cid>`.
   **Given the methodology lesson above, don't trust a clean result from this
   exact profile as proof the residual race is fixed** — it hasn't correctly
   predicted production twice. If you want to actually make progress on the
   residual race locally, consider first trying to make the local environment
   generate genuine *concurrent load* across many unrelated namespaces/routes
   (closer to real conformance suite's ~179 concurrent specs) rather than just
   tuning netem parameters further — that's the untested variable.
5. Run `cert-update-repro.sh` / `secret-delete-repro.sh` per the tooling
   section above, watching for the specific failure signatures described.

## Other useful references

- Origin's actual test source:
  `/Users/btofel/workspace/origin/test/extended/router/external_certificate.go`
  (sibling repo, one level up from this one). Read this directly rather than
  going from memory of what it does — it's the ground truth for the test
  structure (numRoutes=6, RBAC scoping, poll timeouts, etc.).
- `api` repo at `/Users/btofel/workspace/api` for feature gate definitions —
  remember to `git fetch` before trusting it, a stale local checkout gave a
  wrong answer about `RouteExternalCertificate`'s gating once already in this
  session.
- `release` repo at `/Users/btofel/workspace/release` for CI job definitions if
  you need to understand exactly what a periodic job does.
- Existing docs from earlier in this saga, also untracked in this repo root:
  `POST_REVERTS_ANALYSIS_AND_CODE_CHANGES.md`,
  `OCPBUGS-77056-HISTORY-ASYNC-SAR-FIXES.md`. Worth a skim for the full history
  of prior reverts (PR #745→#817 revert, PR #822→#824 revert, PR #825 revert)
  before this v3 branch existed.
- **New tool discovered this session**: the `chai_ocp_ai_helpdesk` MCP server's
  `ask_persona` tool can answer "is this test flaky elsewhere / is there a
  tracked bug" questions by searching Slack/Jira/GitHub/Sippy-style data. Used
  successfully to confirm the 5 "other" router test failures in the 20-run
  batch are pre-existing baseline flakiness unrelated to this PR. Worth using
  again for similar "is this actually our fault" questions — it's fast and
  gives sourced, quantified answers (pass rates, bug links).

## Immediate next steps for the next session

1. Re-read this document.
2. Get a fresh dev cluster (current one expired) if continuing local
   investigation, OR skip local repro entirely and go straight to designing
   Theory B (staleness guard) given local repro's track record on this
   specific issue.
3. Decide: implement Theory B now, or first try to make local repro capture
   genuine multi-namespace concurrent load before trusting any more local
   "it's fixed" results.
4. Whatever is decided, when validating against real CI again: use
   `/payload-aggregate periodic-ci-openshift-hypershift-release-5.0-periodics-e2e-aws-ovn-conformance 10`
   , and manually tally individual job
   results if the aggregator's own summary looks suspicious (cross-check
   against `finished.json` for every one of the 10 job run IDs, don't just
   trust the top-level `passed` boolean, since it applies pass-rate thresholds
   inconsistently across different tests and per its own comments, tests
   without historical baseline data may not be tracked/enforced at all).
   validated against real CI (not just local repro) with a clean result.
