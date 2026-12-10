# S: stage 1–2 acceptance scenarios

Authority: DESIGN v0.2.1 §3.7, §9 and §12. No threshold may be relaxed to obtain a pass.

Use run-owned fixtures in the allowed stand namespaces. Customer code runs only in its ComputePlane. Load and chaos run in cluster Jobs. A blocked prerequisite is not a pass. Preserve evidence before cleanup; never record credentials.

## S1 — KeySecrecy

Steps: After key creation try to retrieve key material through public API, Cozystack API, UI and Secrets as tenant admin/viewer and the other tenant.

Acceptance threshold: **0 disclosures after initial delivery; consumer secret is accessible only to its intended identity**.

Evidence: redacted HTTP/RBAC/UI observations. Result: `tests/e2e/out/<run>/S1.json`.

Requires: controller, gateway.

## S2 — RemoteCodeIsolation

Steps: Submit a remote-code fixture attempting egress and service-account-token reads; test before and after approval.

Acceptance threshold: **0 unapproved launches; approved execution only in customer ComputePlane; 0 management/neighbor access; audit event present**.

Evidence: scan, placement, network and audit evidence. Result: `tests/e2e/out/<run>/S2.json`.

Requires: controller.
