# OCPBUGS-77056: Asynchronous External Certificate Validation History & Resurrection

This document compiles the history of **OCPBUGS-77056** in `openshift/router`, detailing the performance issues at scale, the original async SAR implementation, the subsequent E2E conformance regression, and the design of the resurrection PR (#822).

---

## 1. The Original Scale Bug & Original PR (#745)

### The Scale Issue
In highly populated clusters containing thousands of routes referencing `spec.tls.externalCertificate`, the router experienced severe startup timeouts and entered a `CrashLoopBackOff`. 
* **Cause:** During startup, the router performed synchronous `SubjectAccessReview` (SAR) and `GetSecret` checks for every route referencing an external certificate.
* **Impact:** This created an `O(N * API_latency)` bottleneck. At a scale of 2,000+ routes, the startup probe timed out before the router could validate all routes and begin listening.

### The Original Solution (PR #745)
PR #745 ("Make external cert validation asynchronous") resolved this bottleneck by implementing the **SharedSecretManager** and **RouteSecretManager**:
* **Hybrid Informer:** It started a localized, dynamic informer for secrets referenced by external certificate routes.
* **Asynchronous Cache-backed SAR:** Validation of SAR checks and secret contents was offloaded to background threads using a worker queue and semaphore to throttle concurrent API load.
* **Startup Complete Condition:** Successfully validated routes received `Admitted=True` with reason `ExternalCertificateSARCompleted`.

---

## 2. Reversion & E2E Conformance Regressions (PR #817)

PR #745 was merged but quickly reverted in PR #817 (unblocking TRT-2813) after failing the `RouteExternalCertificate` E2E test in two distinct Hypershift nightly conformance pipelines:
* `aggregated-hypershift-ovn-conformance-5.0`
* `aggregated-hypershift-aks-conformance-5.0`

### Guess/Analysis of the Root Cause
The `RouteExternalCertificate` test asserts that when a referenced secret is deleted, the route's ingress condition transitions to `Admitted=False` with **Reason: `ExternalCertificateValidationFailed`**. Under the original PR #745 implementation, this stayed stuck at `ExternalCertificateSARCompleted/True` and timed out. This occurred due to two contributing bugs:

1. **The Ignored Ingress Condition Reason Comparison:**
   In master, `conditionsEqual()` compared conditions while ignoring any reasons present in the `ignoreIngressConditionReason` set (which contained both `SARCompleted` and `SecretDeleted`), without first verifying if their statuses matched. Thus, a transition from `True` (SARCompleted) to `False` (SecretDeleted) was incorrectly treated as "equal", and the status write in the cluster was completely skipped.
   
2. **Transient State vs. Settled State Race:**
   When the secret was deleted, the informer's `DeleteFunc` was designed to record a transient `ExternalCertificateSecretDeleted/False` status, relying on a separate watch-induced re-evaluation cycle on the main thread to execute `validate()` and record the final settled state `ExternalCertificateValidationFailed/False`. This multi-step transition loop was highly race-prone, added double write load, and often failed to settle before the E2E test polled.

---

## 3. The Resurrection PR (#822) & Fix Architecture

The resurrection PR (#822) re-introduces the performance benefits of asynchronous startup validation while making the transition handling bulletproof and compliant with E2E conformance tests.

### How the Resurrection PR Fixed the Regressions:

1. **Immediate Final Failed State (Fail-Closed):**
   Modified the `DeleteFunc` handler inside `pkg/router/controller/route_secret_manager.go` to directly and immediately record **`ExternalCertificateValidationFailed/False`** upon secret deletion. 
   * This immediately satisfies the E2E test's assertion requirements.
   * It skips the intermediate transient state, reducing API server status writes from 2 to 1 and eliminating write conflicts and watch-induced re-evaluation races.
   * Bypasses the danger of multi-threading: Since `RouterController` executes plugins synchronously under `c.lock`, executing `p.plugin.HandleRoute` inside background handlers is unsafe. Propagating the status update as a single safe write is the only thread-safe design.

2. **Standard Service Account Groups in SubjectAccessReview (SAR):**
   Populated the `Groups` field on all SubjectAccessReview specs with standard service account groups (`system:serviceaccounts`, `system:serviceaccounts:openshift-ingress`, and `system:authenticated`). 
   * Previously, only the service account username string was passed, which failed on clusters where secrets access was granted via standard group-level RBAC bindings (a common practice on production and Hypershift environments).

3. **Message Semantic Consistency:**
   Refined the status message generated during secret deletion to say:
   `"external certificate validation failed: secret \"foo\" deleted for route \"bar\""`
   This maintains perfect diagnostic alignment between the `ValidationFailed` reason and the actual underlying cause.

4. **Robust Testing Hygiene & Clean Rebases:**
   * Replaced global `os.Setenv` mutations with `t.Setenv` inside the `factory_endpointslices_test.go` suite to prevent test runner environment pollution.
   * Modified `StartFakeServerForTest` in `testing/haproxy.go` to use a short, unique prefix (`fake-haproxy-*`) for temporary Unix socket paths. This bypasses the strict 104-character Darwin socket length limit, allowing local test suites to compile and execute with 100% success on macOS development machines without altering production code.

---

## 4. Verification & Confidence

The resurrection branch `OCPBUGS-77056-async-sar-resurrect` was successfully rebased on top of the newest `upstream/master` (which contains Go 1.26 and Kubernetes 1.36.2 dependency bumps plus newly merged curve support). 

* **Unit Tests:** `go test ./pkg/router/...` compiled and completed with **100% success**.
* **Payload Verification:** Aggregated payload qualification run `a0c769f0-86d7-11f1-92e7-546aa0840be4-0` ran the full hypershift OVN conformance suite on OCP 5.0 with our PR built-in. It completed with **10/10 runs succeeding**—empirically proving that the previous 4/10 flaky regression is fully resolved.
