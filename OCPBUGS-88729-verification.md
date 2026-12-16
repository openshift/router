# OCPBUGS-88729 verification

Verified [openshift/router PR 910](https://github.com/openshift/router/pull/910) at `8edc727834a17c0a23d200640a5a1b17bd8530a1` on December 16, 2026. The AWS dev cluster `btofel-261216-pr910` ran OpenShift 4.22.22 and HAProxy 2.8.18. I provisioned it with `~/workspace/selfhelp/ocp-cluster-one-shot.sh`. OpenShift reported installation complete with all six nodes Ready and all 34 cluster operators available. I verified the checksums of the router binary and template deployed from the PR commit.

- Inspected the exact template loaded by the test router. Its whole-value HSTS matcher excludes line breaks, so a multiline annotation cannot render an HSTS directive.
- Valid edge and re-encrypt Routes returned HTTP 200 and the expected `Strict-Transport-Security` header, including supported directives, spaces, a tab, and a quoted `max-age`.
- Both TLS modes returned HTTP 200 without the HSTS header for an unsupported single-line directive. With those annotations in place, changing an unrelated Route from `/before` to `/after` moved the HTTP 200 response to the new path. HAProxy logged a successful reload, `haproxy -c` passed, and the test router had zero restarts during the measured run.
- `TMPDIR=/tmp make check` passed on the PR commit. The shorter path avoids a macOS Unix socket path limit in the test suite.

Live requests went through a port-forward to the isolated test router. Its initial startup required a scoped egress policy. The line-break case was verified by inspecting the deployed matcher. Live traffic used single-line inputs. [Bug acceptance criteria](https://redhat.atlassian.net/browse/OCPBUGS-88729)

Prow confirmed pre-merge verification by `@bentito`. [Verification comment](https://github.com/openshift/router/pull/910#issuecomment-7783855157)
