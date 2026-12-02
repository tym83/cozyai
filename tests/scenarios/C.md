# C: stage 1–2 acceptance scenarios

Authority: DESIGN v0.2.1 §3.7, §9 and §12. No threshold may be relaxed to obtain a pass.

Use run-owned fixtures in the allowed stand namespaces. Customer code runs only in its ComputePlane. Load and chaos run in cluster Jobs. A blocked prerequisite is not a pass. Preserve evidence before cleanup; never record credentials.

## C1 — ComputePlanePlacement

Steps: Create a GPUPod from a GPU template; inspect placement and allocated nvidia.com/gpu; inspect only allowed management namespaces.

Acceptance threshold: **1 simulated GPU; 0 customer workload pods in management namespaces**.

Evidence: GPUPod status, workload Pod/node metadata. Result: `tests/e2e/out/<run>/C1.json`.

Requires: controller.

## C2 — PodAccess

Steps: Create Jupyter template pod; access notebook through public proxy, SSH with a key and web terminal.

Acceptance threshold: **all 3 access methods succeed; wrong SSH key denied**.

Evidence: HTTP, SSH and terminal session outcomes. Result: `tests/e2e/out/<run>/C2.json`.

Requires: controller, gateway.

## C3 — VolumePersistence

Steps: Write a marker to NetworkVolume; stop/restart GPUPod; check marker and metering intervals.

Acceptance threshold: **marker unchanged; stopped GPU cost=0; storage continues**.

Evidence: marker digest and GPU/storage intervals. Result: `tests/e2e/out/<run>/C3.json`.

Requires: controller, meter.

## C4 — TenantIsolation

Steps: Probe network, volumes and APIs in both directions; attempt to read the ComputePlane admin kubeconfig as tenant users.

Acceptance threshold: **0 cross-tenant access; 0 admin kubeconfig disclosure**.

Evidence: probe results and role matrix cells. Result: `tests/e2e/out/<run>/C4.json`.

Requires: controller.

## C5 — SandboxIsolation

Steps: Claim a warm sandbox, execute code; probe denied domains, gateway, Kubernetes and metadata; try its token on another sandbox.

Acceptance threshold: **claim <2s; code succeeds; 0 forbidden network/token access**.

Evidence: claim timing, exec and probe results. Result: `tests/e2e/out/<run>/C5.json`.

Requires: controller, sandbox-api, gateway.

## C6 — WarmPoolQuota

Steps: Fill sandbox warm pool to the tenant quota and request one more.

Acceptance threshold: **warm+claimed <=quota; excess rejected or queued**.

Evidence: quota, pool and pod counts. Result: `tests/e2e/out/<run>/C6.json`.

Requires: controller, sandbox-api.
