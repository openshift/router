# OCPBUGS-77056: Post-Reverts Analysis & Proposed Code Changes

## Timeline

| Date | PR | Event |
|------|----|-------|
| Jul 21 | **#745 merged** | Original async SAR implementation |
| Jul 22 | **#817 merged** | Revert #1: `ExternalCertificateSARCompleted/True` stuck after secret deletion |
| Jul 24 | **#822 merged** | Resurrection with fixes for revert #1 — 10/10 payload tests passed |
| Jul 26 | **#824 merged** | Revert #2: `x509: ECDSA verification failure` — broken cert chain after secret updates |

---

## Two Different Failure Modes Across Two Reverts

### Revert #1 (PR #817 reverting #745): Status Condition Bug

After secret deletion, the route's ingress condition stayed `SARCompleted/True` instead of transitioning to `ValidationFailed/False`. Two contributing factors:

1. `conditionsEqual()` ignored status transitions when one of the reasons belonged to an "ignored" set, masking the `True -> False` status transition.
2. The `DeleteFunc` used a two-step process (transient `SecretDeleted/False` -> settled `ValidationFailed/False`) that was race-prone.

**PR #822 fixed this correctly.**

### Revert #2 (PR #824 reverting #822): Certificate Integrity Bug

`x509: ECDSA verification failure` — the router intermittently serves a **mismatched cert+key pair** after secret updates. In TLS terms, the server presents a certificate containing public key B but signs the handshake with key A (or vice versa), causing the client's ECDSA signature verification to fail.

**This was a different, latent bug that existed in #745 too, but was masked by the status transition bug.** The E2E test in #745 failed on the status condition assertion *before ever reaching the TLS handshake check*. PR #822 fixed the status transition, which exposed the cert integrity race for the first time.

---

## Why 10/10 PR Tests Passed but Nightly Failed (50-70%)

The `x509: ECDSA verification failure` is a timing-sensitive race condition. PR payload tests (`/payload-aggregate-with-prs`) run in environments with tighter timing — lower API latency, less concurrent load. The Hypershift nightly stream has **separated control/data planes** with higher API latency between the data plane (where the router runs) and the control plane (where the API server and etcd live). This widens race windows and makes the race much more likely to trigger.

With a 70% pass rate, the probability of all 10 PR tests passing by chance is `(0.7)^10 = 2.8%` — unlikely but not impossible. With a 50% pass rate, `(0.5)^10 = 0.1%`. The PR test environment likely sits at the favorable end of the timing spectrum.

---

## Root Cause Analysis: Three Contributing Bugs

The cert data flow was traced from secret -> route object -> template plugin -> PEM file -> HAProxy. Three issues were identified.

### Bug 1: Mutation of Shared Informer Cache Object (DATA RACE)

**File:** `pkg/router/controller/route_secret_manager.go:403-404`

`populateRouteTLSFromSecret` mutates the route object **in-place**:

```go
route.Spec.TLS.Certificate = string(secret.Data["tls.crt"])
route.Spec.TLS.Key = string(secret.Data["tls.key"])
```

The `route` pointer comes from `lister.Routes(ns).Get(name)`, which returns a **shared pointer to the informer cache**. Kubernetes informers require cached objects to be treated as read-only/immutable. Callers that need to modify the object must `DeepCopy()` first.

Meanwhile, the secret handler's `UpdateFunc` (`route_secret_manager.go:302-324`) runs on the **informer goroutine** and accesses the same shared object. It calls `isRouteAdmittedTrue(route.DeepCopy(), p.routerName)` at line 320 — the `DeepCopy()` reads ALL fields of the route object, including TLS fields, on the informer goroutine. Simultaneously, the main controller goroutine may be writing to `route.Spec.TLS.Certificate` and `route.Spec.TLS.Key` via `populateRouteTLSFromSecret`.

This creates a **data race**:
- **Main goroutine** writes to `route.Spec.TLS.Certificate` and `route.Spec.TLS.Key`
- **Informer goroutine** reads all fields via `DeepCopy()`

Go's race detector would catch this. In practice, the data race has undefined behavior and could produce corrupted string values for cert or key fields.

### Bug 2: Non-Atomic PEM File Write

**File:** `pkg/router/template/certmanager.go:184`

```go
err := os.WriteFile(fileName, cert, 0644)
```

`os.WriteFile` uses `O_WRONLY|O_CREATE|O_TRUNC`, which **truncates the file first**, then writes the new content. During a cert update, there is a window where the PEM file is truncated (empty) or partially written. If HAProxy reloads during this window, the new HAProxy worker could fail to load the cert or load partial data.

This is more likely to trigger with the async code because it generates **2-3x more HandleRoute calls per route event** due to the SARCompleted status write feedback loop (Bug 3). More HandleRoute calls means more cert file writes and more HAProxy reloads, increasing the probability that a reload coincides with a mid-write PEM file.

The cert data is assembled into a single buffer before writing (`certmanager.go:82-93`):

```go
buffer := bytes.NewBuffer([]byte(certObj.PrivateKey))  // key first
buffer.Write(newLine)
buffer.Write([]byte(certObj.Contents))                 // then cert
```

So the key and cert come from a consistent source (same `certObj`), but the file write itself is the non-atomic operation.

### Bug 3: SARCompleted Status Write Creates a Feedback Loop

**File:** `pkg/router/controller/route_secret_manager.go:209-211`

After every successful `HandleRoute` for an external cert route, the code writes a `SARCompleted` status update:

```go
if err == nil && hasExternalCertificate(route) && (eventType == watch.Added || eventType == watch.Modified) {
    msg := fmt.Sprintf("SAR check and secret load completed for secret %q", route.Spec.TLS.ExternalCertificate.Name)
    p.recorder.RecordRouteUpdate(route, ExtCrtStatusReasonSARCompleted, msg)
}
```

This status write triggers the route informer to see a change, which re-enqueues the route, causing HandleRoute to be called **again**. Combined with the `SecretUpdated` status write from the `UpdateFunc` handler, a single secret update generates a cascade:

1. `SecretUpdated` status write -> re-enqueue -> HandleRoute + cert write + `SARCompleted` status write
2. `SARCompleted` status write -> re-enqueue -> HandleRoute + cert write (stops because `SARCompleted` is already set)

This **doubles** the number of cert writes and HAProxy reloads compared to the pre-async code. In Hypershift with higher latency, these can overlap with other operations, creating timing windows where HAProxy reads a cert file mid-update.

Additionally, the writerlease was changed to use `MaxConcurrentSARChecks` (50) workers. This many workers for status writes is excessive — status updates don't benefit from the same parallelism as SAR API calls. The 50 workers can cause a storm of concurrent status writes, leading to write conflicts and rapid-fire re-enqueues.

---

## Proposed Code Changes

### Phase 1: Fix the Data Races (Must Have)

#### 1. DeepCopy the route before mutating TLS fields

In `HandleRoute` at the `RouteSecretManager` level, DeepCopy the route before calling `populateRouteTLSFromSecret` or passing to the downstream plugin chain. This prevents mutation of the shared informer cache object.

**File:** `pkg/router/controller/route_secret_manager.go`

In `HandleRoute` (around line 108), after all validation/registration logic but before `populateRouteTLSFromSecret` and `p.plugin.HandleRoute`:

```go
// DeepCopy the route before mutating TLS fields to avoid corrupting the
// shared informer cache object. The informer cache must be treated as
// read-only; populateRouteTLSFromSecret writes Certificate and Key
// in-place, which would race with informer goroutines reading the same
// object.
route = route.DeepCopy()
```

This must happen before:
- `populateRouteTLSFromSecret(route)` (which writes to `route.Spec.TLS.Certificate` and `route.Spec.TLS.Key`)
- `p.plugin.HandleRoute(eventType, route)` (which passes the route down the plugin chain)

The DeepCopy should also be applied in `validateAndRegister` before calling `populateRouteTLSFromSecret`.

#### 2. Verify all secret handlers use DeepCopy properly

In `generateSecretHandler`, all three handlers (Add/Update/Delete) fetch the route from the lister and should DeepCopy before any use:

- `UpdateFunc` (line 320): Already calls `route.DeepCopy()` for `isRouteAdmittedTrue` — good, but the original `route` pointer (undeepcoped) is still passed to `RecordRouteUpdate`/`RecordRouteRejection`. These record functions may read additional fields. Use the DeepCopy for all subsequent operations.
- `AddFunc` (line 289): Fetches route from lister but does NOT DeepCopy before passing to `RecordRouteRejection`.
- `DeleteFunc` (line 350): Same — does NOT DeepCopy before passing to `RecordRouteRejection`.

All three handlers should DeepCopy the route immediately after fetching from the lister.

#### 3. Run with Go race detector

```bash
go test -race ./pkg/router/...
```

This should be run as part of CI to catch any remaining data races. Consider adding `-race` to the unit test CI configuration for the router.

### Phase 2: Make Cert Writes Atomic (Must Have)

#### 4. Atomic PEM file write via temp+rename

**File:** `pkg/router/template/certmanager.go:182-191`

Change `simpleCertificateWriter.WriteCertificate` from:

```go
func (cm *simpleCertificateWriter) WriteCertificate(directory string, id string, cert []byte) error {
    fileName := filepath.Join(directory, id+".pem")
    err := os.WriteFile(fileName, cert, 0644)
    if err != nil {
        log.Error(err, "error writing certificate file", "file", fileName)
        return err
    }
    return nil
}
```

To:

```go
func (cm *simpleCertificateWriter) WriteCertificate(directory string, id string, cert []byte) error {
    fileName := filepath.Join(directory, id+".pem")

    // Write to a temporary file first, then atomically rename.
    // This prevents HAProxy from reading a truncated or partially-written
    // PEM file during a reload that coincides with a cert update.
    tmpFile, err := os.CreateTemp(directory, id+"*.pem.tmp")
    if err != nil {
        log.Error(err, "error creating temp certificate file", "directory", directory)
        return err
    }
    tmpName := tmpFile.Name()

    if _, err := tmpFile.Write(cert); err != nil {
        tmpFile.Close()
        os.Remove(tmpName)
        log.Error(err, "error writing temp certificate file", "file", tmpName)
        return err
    }
    if err := tmpFile.Close(); err != nil {
        os.Remove(tmpName)
        log.Error(err, "error closing temp certificate file", "file", tmpName)
        return err
    }
    if err := os.Chmod(tmpName, 0644); err != nil {
        os.Remove(tmpName)
        log.Error(err, "error setting permissions on temp certificate file", "file", tmpName)
        return err
    }
    if err := os.Rename(tmpName, fileName); err != nil {
        os.Remove(tmpName)
        log.Error(err, "error renaming temp certificate file", "tmpFile", tmpName, "targetFile", fileName)
        return err
    }

    return nil
}
```

`os.Rename` is atomic on Linux (same filesystem), so HAProxy will always read either the old PEM or the new PEM, never a truncated/empty file.

### Phase 3: Reduce Reload Churn (Should Have)

#### 5. Eliminate the SARCompleted status write feedback loop

**File:** `pkg/router/controller/route_secret_manager.go:209-211`

The unconditional `RecordRouteUpdate(SARCompleted)` after every successful HandleRoute causes a gratuitous re-enqueue. Change it to only write SARCompleted on the **first** successful validation by checking whether the route already has a `SARCompleted` or equivalent admitted condition:

```go
if err == nil && hasExternalCertificate(route) && (eventType == watch.Added || eventType == watch.Modified) {
    // Only emit SARCompleted if the route doesn't already have an admitted
    // condition with an ext-cert reason. This prevents a status-write
    // feedback loop where SARCompleted triggers re-enqueue, which triggers
    // another HandleRoute, which writes SARCompleted again.
    if !isRouteAdmittedWithExtCertReason(route, p.routerName) {
        msg := fmt.Sprintf("SAR check and secret load completed for secret %q", route.Spec.TLS.ExternalCertificate.Name)
        p.recorder.RecordRouteUpdate(route, ExtCrtStatusReasonSARCompleted, msg)
    }
}
```

Where `isRouteAdmittedWithExtCertReason` checks if the route's ingress condition is already `Admitted=True` with a reason in the `ignoreIngressConditionReason` set (meaning it already has a SARCompleted, SecretUpdated, or similar reason).

#### 6. Decouple writerlease worker count from SAR semaphore

**File:** `pkg/cmd/infra/router/template.go`

The writerlease currently uses `routeapihelpers.MaxConcurrentSARChecks` (50) as its worker count. Status updates to the API server don't need 50 concurrent workers. Change to use a small fixed number:

```go
// Use a small number of workers for the writerlease. Status updates to the
// API server don't benefit from high parallelism and excessive workers can
// cause a storm of concurrent status writes leading to write conflicts.
writerlease.New(time.Minute, 3*time.Second, 3)
```

The SAR semaphore (channel of size 50 in `routeapihelpers/validation.go`) remains unchanged — SAR checks benefit from concurrency during startup.

### Phase 4: Validation (Must Have)

#### 7. Unit tests that expose the races on current code

Write tests that **fail on the current (unfixed) code** and **pass after the fixes**:

1. **Data race test (Bug 1):** A test run with `-race` that exercises `populateRouteTLSFromSecret` on one goroutine while a simulated informer handler calls `route.DeepCopy()` on the same shared route object from another goroutine. The Go race detector should fire on the current code, confirming the shared-cache mutation race.

2. **PEM atomicity test (Bug 2):** A test that writes a PEM file via `WriteCertificate` on one goroutine while reading the same file from another goroutine in a tight loop, asserting the reader never sees a truncated or empty file. This should demonstrate the non-atomic write window on the current code.

3. **Feedback loop test (Bug 3):** A test that counts the number of `HandleRoute` invocations triggered by a single secret update. On the current code this should show 2+ invocations; after the guard is added, it should show 1.

These unit-level tests are the real validation — they prove the race exists and that the fix eliminates it, without requiring a live cluster.

#### 8. Extended payload testing via PR

`/payload-aggregate` requires an open PR, so the sequence is:

1. Make the fixes on the branch
2. Open the PR
3. Run `/payload-aggregate-with-prs periodic-ci-openshift-hypershift-release-5.0-periodics-e2e-aws-ovn-conformance 20 openshift/router#<PR>` from the PR
4. Require **20/20 passes** before merging

The statistical reasoning for 20 runs instead of 10:

| True Pass Rate | P(10/10 pass) | P(20/20 pass) |
|---------------|---------------|---------------|
| 100% | 100% | 100% |
| 95% | 59.9% | 35.8% |
| 90% | 34.9% | 12.2% |
| 80% | 10.7% | 1.2% |
| 70% | 2.8% | 0.08% |

20 runs provide much stronger statistical confidence that the fix is genuine, not a lucky streak. The previous PR (#822) passed 10/10 but had a true pass rate around 50-70% in nightly — 20 runs would have caught that.

---

## Summary of Changes by File

| File | Change | Phase |
|------|--------|-------|
| `pkg/router/controller/route_secret_manager.go` | DeepCopy route before mutating TLS fields | Phase 1 |
| `pkg/router/controller/route_secret_manager.go` | DeepCopy route in all secret handlers | Phase 1 |
| `pkg/router/controller/route_secret_manager.go` | Guard SARCompleted write to prevent feedback loop | Phase 3 |
| `pkg/router/template/certmanager.go` | Atomic PEM file write (temp + rename) | Phase 2 |
| `pkg/cmd/infra/router/template.go` | Reduce writerlease workers from 50 to 3 | Phase 3 |

Phase 1 and Phase 2 are **must have** fixes that address the direct root causes.
Phase 3 changes are **should have** improvements that reduce the probability of hitting race windows.
Phase 4 is validation to confirm the fixes work before submitting.
