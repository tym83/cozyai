# J: stage 1–2 acceptance scenarios

Authority: DESIGN v0.2.1 §3.7, §9 and §12. No threshold may be relaxed to obtain a pass.

Use run-owned fixtures in the allowed stand namespaces. Customer code runs only in its ComputePlane. Load and chaos run in cluster Jobs. A blocked prerequisite is not a pass. Preserve evidence before cleanup; never record credentials.

## J1 — GPUCustomerJourney

Steps: Register customer, top up through billing, launch Jupyter with fake GPU, use proxy/SSH, stop with retained volume and compare bill.

Acceptance threshold: **all journey steps succeed; report/invoice difference=0.00**.

Evidence: API/UI steps, volume digest and invoice comparison. Result: `tests/e2e/out/<run>/J1.json`.

Requires: controller, gateway, meter.

## J2 — ServerlessJourney

Steps: Deploy unchanged RunPod handler, submit 100 jobs, observe 0 to N to 0 workers, webhook delivery and billing.

Acceptance threshold: **100 COMPLETED; scale 0->N->0; webhook and usage for every applicable job**.

Evidence: job IDs, scale timeline, receiver and usage events. Result: `tests/e2e/out/<run>/J2.json`.

Requires: controller, serverless, meter.

## J3 — TokenCustomerJourney

Steps: Create a key, use provider model through OpenAI SDK, stream and batch requests, exceed limits and inspect model usage.

Acceptance threshold: **SDK+stream+batch succeed; limits enforced; usage attributed to model**.

Evidence: SDK outcomes, rejection codes and model usage. Result: `tests/e2e/out/<run>/J3.json`.

Requires: controller, gateway, meter.
