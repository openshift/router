# OCPBUGS-77056: recover external-certificate routes without the resync storm

Written 2026-10-09 as the starting point for the next work session. The goal is
to keep the async SAR and external-certificate correctness fixes in router PRs
[#828](https://github.com/openshift/router/pull/828) and
[#858](https://github.com/openshift/router/pull/858), restore admission of 2,000
external-certificate routes in roughly the time seen before the regression,
and demonstrate that the Origin payload tests still pass. This is an approach
and evidence record; the proposed fix has **not** been implemented or tested in
payload CI.

## Read this result first

The 30-second Secret informer resync is the strongest explanation for the
observed scale regression. Removing only that resync from the exact PR #858
merge image changed the fresh 2,000-route test from 604 admitted after 622
seconds to 2,000 admitted in 135 seconds. The original PR #745 image admitted
2,000 in 123 seconds. This establishes a performance cause in the local test;
it does **not** establish that dropping the resync alone preserves HyperShift
payload behavior. The commit that introduced resync also moved route
registration ahead of initial SAR validation, so previous successful payload
runs cannot distinguish those two changes.

The most promising path is: keep registration before SAR and every later
correctness fix; stop periodic cache replay from reaching the expensive Secret
update handler; explicitly retry routes whose initial SAR validation fails.
Run the actual aggregated payload jobs before treating this as fixed. If they
still expose a missed Secret update, investigate the watch and use a bounded
**authoritative API read** to recover it; cache resync cannot fetch an update
that is absent from the cache.

## Evidence and history

| Router image / source | Fresh local scale result | Meaning |
| --- | --- | --- |
| `quay.io/btofel/router:pr858-4160f9e-amd64-20261008`, PR #858 merge `4160f9e04d27dc3a9419b0d2e0f873629b67cf40` | 604/2,000 admitted after 622 s; 0 rejected | 30 s resync is present; admission kept making very slow progress. |
| `quay.io/btofel/router:pr745-738a955-amd64-20261008`, PR #745 merge `738a955cee31dfa97ee191c2aedd8168dc7f60ec` | 2,000/2,000 in 123 s; 0 rejected | Performance reference only. PR #745 lacked later payload regression fixes. |
| `quay.io/btofel/router:pr858-noresync-diagnostic-amd64-20261008`, PR #858 plus only `NewSharedIndexInformer(..., 0, ...)` | 2,000/2,000 in 135 s; 0 rejected | Isolates the resync change as the local scale cause. No payload aggregate has been run on this variant. |

All three tests used the same 4.22.17 development cluster, a fresh
`router-scale-test` namespace each time, 2,000 distinct Secrets and Routes,
and namespace-wide `get/list/watch` Secret permission. The script is
[`scale-test.sh`](./scale-test.sh); it now defaults to the `290a2b76f` PR #863
candidate image, so pass an explicit image for historical controls. Its exit
code does not distinguish success from a reported
stall: inspect its final admitted/rejected counts. Logs, if still present:

```
/private/tmp/pr858-4160f9e-scale-20261008.log
/private/tmp/pr745-738a955-scale-20261008.log
/private/tmp/pr858-noresync-diagnostic-scale-20261008.log
```

PR #858 was merged to `release-4.22` on 2026-10-01, after 4.22.17. The
4.22.17 shipped router did not contain this backport; the experiments above
used explicit custom router images. The important commit is
[`647b13d9`](https://github.com/openshift/router/commit/647b13d90ce33abe19f41ac0b0ec5528689fddab)
from PR #828, later backported by #858. It made **two** changes in one commit:

1. Register the route with `SharedSecretManager` before the initial SAR. This
   keeps a route subscribed to Secret events if an API server briefly denies
   SAR while RBAC propagates. Preserve this ordering.
2. Change the Secret informer resync period from `0` to `30*time.Second` as a
   proposed recovery from a missed watch event. The commit describes a
   HyperShift certificate-rotation timeout, but does not isolate the resync's
   effect from the registration change.

The client-go implementation vendored here calls `store.Resync()` on cached
objects; it does not issue an authoritative Secret Get/List. Equal old/new
resource versions are sent to handlers as resync updates. In
`pkg/router/controller/route_secret_manager.go`, `UpdateFunc` currently treats
every callback as a real change: it invalidates SAR cache, writes a route
status update, copies and propagates cert data, calls `Commit()`, and schedules
a delayed validation (three SAR checks plus Secret Get). The shared manager
dispatches each Secret callback to the associated route handlers serially.
At 2,000 distinct Secrets, repeating this every 30 seconds creates a large
volume of route status, API, and reload work while initial admission is still
in progress. A cache-only resync also cannot retrieve an unseen new cert.
Normal watch reconnect/relist is separate from the configured resync period.

Changing resync to 30 seconds **only for restricted per-Secret informers** was
also tried (`quay.io/btofel/router:pr858-scoped-resync-diagnostic-amd64-20261008`).
Local 6-route cert rotation and Secret deletion checks passed. A subsequent
RBAC-revocation plus Secret update check showed all six routes first rejected,
then several changed back to `Admitted=True` on equal-version callbacks while
the router service account still lacked Secret access. Some remained True for
more than 60 seconds. Router logs showed equal old/new Secret versions, SAR
denial, and a rejection status write skipped by contention tracking. A direct
HTTPS check did **not** establish that a certificate continued to be served,
so the observed defect is a status/correctness bounce. This rejects the
restricted-only resync idea as a final change.

The no-resync diagnostic image passed a local Origin-like test of three cert
rotations across six routes; the new CA was served within 3–4 seconds each
time. After a separate RBAC revocation, all six routes remained
`ExternalCertificateValidationFailed/False` beyond two 30-second periods.
These local checks are encouraging, but the earlier
[`HANDOFF-OCPBUGS-77056-v3.md`](./HANDOFF-OCPBUGS-77056-v3.md) records two
instances where clean local tests were followed by HyperShift payload
failures. Local CSVs, if still present, are in `/private/tmp/` with the names
`noresync-cert-update-20261008.csv`, `scoped-resync-cert-update-20261008.csv`,
and `scoped-resync-secret-delete-20261008.csv`.

## What the payload tests exercise

Read the actual Origin test at
[`../origin/test/extended/router/external_certificate.go`](../origin/test/extended/router/external_certificate.go)
before changing event behavior. Its valid setup creates **six routes sharing
one Secret** (six is deliberate for the route status contention tracker),
grants Secret `get/list/watch` through a Role with `resourceNames` limited to
that Secret, waits for router service account access, and then creates routes.
This drives the **restricted per-Secret informer** path. The 2,000-route scale
script grants namespace-wide access and drives the **unrestricted per-namespace
informer** path; both matter.

The Origin `RouteExternalCertificate` specs check initial HTTPS reachability;
Secret deletion settling at `Admitted=False` with reason
`ExternalCertificateValidationFailed`; re-creation with and without RBAC;
certificate rotation serving the **new** CA; Secret update after RBAC
revocation settling at `ValidationFailed/False`; and route changes to a new,
same, or removed external certificate. The cert rotation and status polls
allow about three minutes. A clean local scale run does not cover these
transitions.

## Proposed implementation sequence

1. Start from the latest target branch, inspect the PR #828/#858 history, and
   isolate the 30-second resync in `pkg/router/controller/shared_secret_manager.go`.
   Restore the zero resync period while preserving register-before-SAR and
   the later deletion race, stale-cert, atomic PEM, SAR-group, and delayed
   RBAC-check fixes. Do not copy PR #745 wholesale: its payload regressions
   were real. Add an early return for equal Secret UID and resource version in any
   handler path that can still receive such callbacks, so unchanged data
   cannot write status, call `Commit()`, or invalidate SAR cache. A zero
   resync period may already suppress those callbacks in client-go; the guard
   makes the handler invariant explicit and testable.
2. Handle transient **initial** validation failure directly. Keep the route
   registered, leave it rejected, and enqueue its namespace/name (and check
   route UID/reference when processed) in a lifecycle-managed, rate-limited
   retry queue. Bound worker concurrency and retry rate; avoid one timer or
   goroutine per failed route and avoid revalidating all admitted routes.
   Before retrying, fetch the current route, skip deleted routes and changed
   Secret references, invalidate any cached SAR decision that would hide RBAC
   propagation, and perform the full current SAR/Secret validation. A retry
   that passes must propagate the cert through the normal plugin path and
   record admission; a retry that fails must remain rejected. The existing
   `HandleRoute(watch.Modified)` path does not automatically write
   `SARCompleted` for an already registered route, so explicitly design the
   successful re-admission step. Serialize it with Secret deletion and cert
   refresh using the existing route lock/guards. Cancel or forget the retry
   when the route is removed or its reference changes.
3. Guard the **genuine Secret update** fast path for a route that never passed
   validation or is currently rejected. `UpdateFunc` currently writes an
   admitted status before its delayed SAR recheck. Such a route needs full
   validation before it can be admitted. Previously validated routes still
   need the immediate cert refresh, serialized plugin propagation, rate-limited
   HAProxy commit, and delayed fresh SAR recheck used by PR #858. Keep the
   deletion/recreation rejection authoritative, including when a retry and
   informer event race. A route status from the informer cache can lag; use
   the router's validated state and current API result carefully rather than
   assuming a stale condition proves authorization.
4. Run the code and payload tests below. If a payload run still times out on
   rotation with the old cert, collect router logs showing the observed Secret
   resource version, informer events, route state, and HAProxy reloads. If
   the watch truly never delivers a newer version, add a **bounded,
   staggered authoritative Secret Get/List** for affected references and
   compare resource versions before reprocessing. Set a global request
   budget that remains reasonable with 2,000 distinct Secrets. A periodic
   cache replay cannot solve a Secret update absent from the cache.

This is a hypothesis-driven sequence, not a claim that a new retry queue is
the exact historical payload fix. The first payload aggregate on the
zero-resync candidate will help isolate the coupled PR #828 changes. If the
queue or refresh path needs restructuring, preserve these invariants: a route
that has never validated or is already rejected cannot be re-admitted without
a fresh successful validation; no False-to-True bounce while a Secret is
deleted or SAR denies; new cert reaches all six shared routes promptly; no
periodic 2,000-route work burst.

## Validation before and after opening a PR

- Add meaningful Go unit tests in `pkg/router/controller` for initial SAR
  deny-then-allow with an unchanged Secret; continued denial; route deletion
  or Secret-reference change during retry; equal-version callback causing no
  SAR/status/commit work; actual Secret version update refreshing a cert;
  deletion and re-creation; and RBAC revocation plus Secret update remaining
  rejected. Exercise the six-route shared-Secret topology and the race where
  a retry could overwrite a deletion rejection. Check both restricted and
  unrestricted informer behavior where practical.
- Run `make verify check` on each logical commit as required by `AGENTS.md`.
  Run the relevant controller race tests if concurrency changes. Keep commits
  reviewable and rebase on the current branch; no merge commits.
- Build the candidate router image from the **exact commit** being tested.
  On the development cluster, run [`scale-test.sh`](./scale-test.sh) with that
  image and a fresh namespace. Require 2,000/2,000 admitted, zero rejected,
  and progress in the same order of magnitude as the 123–135-second controls
  on the same setup. Watch route status and router/API/reload activity after
  admission as well. Record the image digest, commit, timing, and log; the
  script's process exit status alone is insufficient.
- Run the Origin-like local harness at `../router-cert-repro/` with one Secret
  shared by six Routes and `resourceNames` RBAC: certificate rotation with
  the new CA, deletion then re-creation, and RBAC revocation with a Secret
  update. Confirm settled status and actual HTTPS certificate where the
  scenario calls for it. Observe revoked routes beyond 60 seconds so a
  delayed re-admission is visible. Local results are a quick gate; the
  aggregate jobs below decide whether the payload regression is addressed.

### PR comment commands

The [OpenShift pull-request payload documentation](https://docs.ci.openshift.org/release-oversight/pull-request-testing/#payload-aggregate)
defines `/payload-aggregate <periodic-job> <count>` on the PR. Post **one
command per comment**, using `10` runs. A historical `20`-run aggregate on
PR #828 crashed inside the aggregator (`index out of range [20] with length
13`), so repeat a 10-run batch if more evidence is needed. Check that the bot
acknowledges each command, links its qualification run, and builds a payload
with the candidate PR SHA/router image. The comments themselves should
contain only the command line.

For a **mainline PR**, run both HyperShift conformance platforms. The local
`openshift/release` checkout dated 2026-09-30 has these 5.1 periodic names;
check the currently active stream and its job definition when the PR opens:

```
/payload-aggregate periodic-ci-openshift-hypershift-release-5.1-periodics-e2e-aws-ovn-conformance 10
/payload-aggregate periodic-ci-openshift-hypershift-release-5.1-periodics-e2e-azure-aks-ovn-conformance 10
```

For the **release-4.22 backport PR**, run both 4.22 HyperShift configurations
against that PR's payload:

```
/payload-aggregate periodic-ci-openshift-hypershift-release-4.22-periodics-e2e-aws-ovn-conformance 10
/payload-aggregate periodic-ci-openshift-hypershift-release-4.22-periodics-e2e-azure-aks-ovn-conformance 10
```

The historical PR #828 investigation used the 5.0 AWS job, and the Azure AKS
conformance stream also exposed the original regression. If a release-5.0 PR
is needed, or the PR payload tool supports testing this candidate in 5.0,
run these as well:

```
/payload-aggregate periodic-ci-openshift-hypershift-release-5.0-periodics-e2e-aws-ovn-conformance 10
/payload-aggregate periodic-ci-openshift-hypershift-release-5.0-periodics-e2e-azure-aks-ovn-conformance 10
```

An upgrade aggregate was also run on PR #828. Use it for upgrade coverage
when the PR branch/payload is compatible with that stream:

```
/payload-aggregate periodic-ci-openshift-release-main-ci-5.0-upgrade-from-stable-4.22-e2e-gcp-ovn-rt-upgrade 10
```

The local release checkout also defines a 5.1 counterpart:

```
/payload-aggregate periodic-ci-openshift-release-main-ci-5.1-upgrade-from-stable-5.0-e2e-gcp-ovn-rt-upgrade 10
```

Job definitions are in
[`../release/ci-operator/jobs/openshift/hypershift/`](../release/ci-operator/jobs/openshift/hypershift/)
and
[`../release/ci-operator/jobs/openshift/release/openshift-release-main-periodics.yaml`](../release/ci-operator/jobs/openshift/release/openshift-release-main-periodics.yaml).
If the bot rejects a job or the target test is skipped, select the matching
current periodic and rerun. A job name alone does not prove the external-cert
spec executed.

### Inspect every aggregate child run

The aggregate's top-level pass uses historical pass-rate thresholds. Inspect
its `job-run-summary` and `aggregation-testrun-summary.html` panels, then
open each of the ten child Prow runs. Verify `finished.json`, JUnit, and
`e2e.log` for each run; count target-test passes, failures, and skips yourself.
The [payload-testing documentation](https://docs.ci.openshift.org/release-oversight/payload-testing/#aggregated-jobs)
explains the aggregation. Do not accept a green top-level result if a target
scenario failed or was skipped.

Look specifically for:

| Origin scenario | Required observation / failure signature |
| --- | --- |
| `and the secret is updated` → `then also routes are reachable` | All six routes serve the new CA within the three-minute poll. An `x509: certificate signed by unknown authority` or ECDSA verification failure after rotation means the old/wrong cert may still be served; capture the failed route, Secret RVs, and router reload log. |
| `and the secret is deleted` → `then routes are not reachable` | All six reach `Admitted=False`, reason `ExternalCertificateValidationFailed`, without a later True bounce. |
| Secret re-created, with and without RBAC | With access, cert-serving recovers. Without access, routes remain rejected; watch for contention-tracker-skipped status writes. |
| Secret updated after RBAC permissions are dropped | Eventually all six settle at `ValidationFailed/False`; no retry, status update, or resync may re-admit them while SAR denies. |
| Route changed to a new, same, or removed external cert | Correct cert/default cert and expected admission behavior; no stale cert overwrite. |

Also inspect unexpected router test failures, Secret update handler counts,
same-RV callbacks, SAR/API bursts, HAProxy reload loops, and route status
churn. Classify failures against the corresponding job baseline; do not
dismiss a target `RouteExternalCertificate` failure because the aggregate
passed. If a run never reached the test because installation failed, record
that separately and obtain a valid run. A candidate should have clean target
test execution across the required 10-run batches on both platforms before
backporting or declaring the payload regression resolved.

## Starting state and references

- The main checkout was `master` at `d5cf9f2a` on 2026-10-09. Fetch current
  upstream state before working; this handoff made no tracked code changes.
  The original PR #828/#858 histories and older notes are in
  [`OCPBUGS-77056-HISTORY-ASYNC-SAR-FIXES.md`](./OCPBUGS-77056-HISTORY-ASYNC-SAR-FIXES.md),
  [`POST_REVERTS_ANALYSIS_AND_CODE_CHANGES.md`](./POST_REVERTS_ANALYSIS_AND_CODE_CHANGES.md),
  and [`HANDOFF-OCPBUGS-77056-v3.md`](./HANDOFF-OCPBUGS-77056-v3.md).
- The isolated PR #858 worktree, if still present, is
  `/private/tmp/router-pr858-4160f9e`. Its `shared_secret_manager.go` has
  the one-line zero-resync diagnostic edit. Do not assume temporary files
  survive; the commit hashes, results, and rationale above are sufficient.
- On 2026-10-08 the development cluster had the no-resync diagnostic image
  on two Ready router pods, CVO and ingress-operator scaled to zero, and a
  `router-scale-test` namespace with 2,000 test Routes/Secrets. Verify the
  current cluster context and state before touching it. The earlier user
  explicitly requested no cluster restoration after testing.
