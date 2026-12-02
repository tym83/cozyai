# A: stage 1–2 acceptance scenarios

Authority: DESIGN v0.2.1 §3.7, §9 and §12. No threshold may be relaxed to obtain a pass.

Use run-owned fixtures in the allowed stand namespaces. Customer code runs only in its ComputePlane. Load and chaos run in cluster Jobs. A blocked prerequisite is not a pass. Preserve evidence before cleanup; never record credentials.

## A1 — ModelSupplyChain

Steps: Reject unsafe pickle and unapproved remote code; approve a scanned safetensors revision; replace one artifact and retry activation.

Acceptance threshold: **0 unsafe activations; digest mismatch rejected**.

Evidence: scan report, AI-BOM, approval and pod events. Result: `tests/e2e/out/<run>/A1.json`.

Requires: controller.

## A2 — OpenAICompatibility

Steps: Create CPU Qwen2.5-0.5B-Instruct and small embedding endpoints; call chat, completions, responses, embeddings and models with the OpenAI Go SDK; stream chat and send tool/JSON-schema requests.

Acceptance threshold: **5 APIs succeed; stream has >1 chunk; tools/schema unchanged**.

Evidence: SDK responses, chunk counts and backend request evidence. Result: `tests/e2e/out/<run>/A2.json`.

Requires: controller, gateway.

## A3 — SingleActivation

Steps: Wait for Idle; launch a tenant-aiprov Job issuing 50 simultaneous calls; watch activation and replica transitions; repeat with unavailable capacity and exhausted quota.

Acceptance threshold: **50 concurrent; exactly 1 activation; response or 503+Retry-After by 120s; distinct capacity/quota errors**.

Evidence: Job results, Lease events and endpoint transitions. Result: `tests/e2e/out/<run>/A3.json`.

Requires: controller, gateway.

## A4 — StreamDrain

Steps: Start a long response; trigger idle timeout and scale-down during streaming; consume the complete stream.

Acceptance threshold: **0 truncated streams**.

Evidence: chunk timestamps, final usage and scale events. Result: `tests/e2e/out/<run>/A4.json`.

Requires: controller, gateway.

## A5 — KeyRevocation

Steps: Create a restricted key; access a forbidden model and list models; revoke key; probe every replica, then repeat during a database outage.

Acceptance threshold: **403 forbidden model; 0 forbidden models listed; revoke propagation <=5s including DB outage**.

Evidence: HTTP codes per replica and propagation timing. Result: `tests/e2e/out/<run>/A5.json`.

Requires: controller, gateway.

## A6 — DistributedLimits

Steps: Use three gateway replicas; configure 60 RPM and 10000 TPM; submit 200 parallel streams from a Job; repeat at the key budget boundary.

Acceptance threshold: **accepted <=63 requests/min; tokens <=10000 plus at most one request per replica; budget overshoot <= documented reservation+journal bound**.

Evidence: in-cluster load distribution, reservations and priced usage. Result: `tests/e2e/out/<run>/A6.json`.

Requires: controller, gateway, meter.

## A7 — TokenAccounting

Steps: Compare model usage and ledger for completed, client-aborted and backend-error requests.

Acceptance threshold: **exact token match; abort estimated=true; model errors cost=0**.

Evidence: request IDs, model usage, ledger events. Result: `tests/e2e/out/<run>/A7.json`.

Requires: controller, gateway, meter.

## A8 — ModelIsolation

Steps: Use both tenant keys to list/call provider and private endpoints; attempt direct network access from each ComputePlane to the other.

Acceptance threshold: **provider visible to both; 0 cross-tenant model/network successes**.

Evidence: bidirectional HTTP results and network probe logs. Result: `tests/e2e/out/<run>/A8.json`.

Requires: controller, gateway.

## A9 — Canary

Steps: Set revision weights 90/10; send 1000 requests inside a Job; roll back weights while sending requests.

Acceptance threshold: **canary share 7..13%; 0 rollback request failures**.

Evidence: revision counts and timeline. Result: `tests/e2e/out/<run>/A9.json`.

Requires: controller, gateway.

## A10 — LoRA

Steps: Attach two compatible LoRA adapters to one base; call each by its distinct public name.

Acceptance threshold: **2 distinct adapter names route to the intended adapters**.

Evidence: routing metadata and responses. Result: `tests/e2e/out/<run>/A10.json`.

Requires: controller, gateway.
