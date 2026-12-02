# G: stage 1–2 acceptance scenarios

Authority: DESIGN v0.2.1 §3.7, §9 and §12. No threshold may be relaxed to obtain a pass.

Use run-owned fixtures in the allowed stand namespaces. Customer code runs only in its ComputePlane. Load and chaos run in cluster Jobs. A blocked prerequisite is not a pass. Preserve evidence before cleanup; never record credentials.

## G6 — GitOpsRebuild

Steps: Apply provider/customer configuration from Flux; remove and recreate the isolated test namespace; reconcile and compare specs and newly issued consumer keys.

Acceptance threshold: **all declared specs restored; secretTarget keys differ and old keys revoked**.

Evidence: Flux revision, normalized manifest digests, key fingerprints; never delete shared tenant namespaces automatically. Result: `tests/e2e/out/<run>/G6.json`.

Requires: controller, gateway, meter.

## G7 — GitOpsOwnership

Steps: Write a Git-managed object through public API; export an API-created object, apply from Git and repeat the write.

Acceptance threshold: **409 managed_by_gitops; export has no status/uid/resourceVersion/managedFields or material; handoff becomes read-only**.

Evidence: HTTP results and sanitized export. Result: `tests/e2e/out/<run>/G7.json`.

Requires: controller, gateway.
