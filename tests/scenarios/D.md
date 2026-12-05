# D: stage 1–2 acceptance scenarios

Authority: DESIGN v0.2.1 §3.7, §9 and §12. No threshold may be relaxed to obtain a pass.

Use run-owned fixtures in the allowed stand namespaces. Customer code runs only in its ComputePlane. Load and chaos run in cluster Jobs. A blocked prerequisite is not a pass. Preserve evidence before cleanup; never record credentials.

## D1 — IntervalProducts

Steps: Start and stop a GPU pod, worker, sandbox, VM and warm ComputePlane node; inspect interval states.

Acceptance threshold: **all 5 products recorded; start/checkpoint/close ordered; no duplicate IDs**.

Evidence: interval IDs, source timestamps and states. Result: `tests/e2e/out/<run>/D1.json`.

Requires: controller, meter.

## D2 — MeterChaos

Steps: Run chaos from a Job in an allowed tenant: stop meter for 180s, delete test pods, stop a test node and simulate +2s clock skew; compare with independent Kubernetes audit/kubelet records.

Acceptance threshold: **outage 180s; skew 2s; shared error <=0.5%; dedicated <=0.1%**.

Evidence: audit/kubelet baseline, agent replay and reconciliation report. Result: `tests/e2e/out/<run>/D2.json`.

Requires: controller, meter.

## D3 — DailyReconciliation

Steps: Compare one daily metering report with independent audit and kubelet records.

Acceptance threshold: **shared discrepancy <0.5%; dedicated <0.1%**.

Evidence: independent baseline and reconciliation output. Result: `tests/e2e/out/<run>/D3.json`.

Requires: controller, meter.

## D4 — Prepayment

Steps: Attempt start below minimum; top up, run to zero, observe stop and storage; oscillate balance below resume hysteresis.

Acceptance threshold: **below-minimum start denied; stop <=60s; storage continues; 0 hysteresis flaps**.

Evidence: balance ledger and admission/stop timeline. Result: `tests/e2e/out/<run>/D4.json`.

Requires: controller, gateway, meter.

## D5 — SuspendResume

Steps: For each product exercise UsagePolicy suspension and resume in DESIGN 9.5 order.

Acceptance threshold: **admission closes before stop; resume reverses order; queue/volume retained; sandbox not resurrected**.

Evidence: per-product state timeline. Result: `tests/e2e/out/<run>/D5.json`.

Requires: controller, gateway, meter, sandbox-api, serverless.

## D6 — GPUQuota

Steps: Change GPU class budget and inspect ClusterQueue/ResourceQuota; request excess resources.

Acceptance threshold: **both quota projections agree; excess denied or queued with one reason**.

Evidence: quota generations and admission status. Result: `tests/e2e/out/<run>/D6.json`.

Requires: controller.

## D7 — KueueFairness

Steps: Run two competing queues in one cohort; preempt interruptible work.

Acceptance threshold: **fair cohort sharing; preempted workload receives SIGTERM and webhook**.

Evidence: queue shares, termination and receiver logs. Result: `tests/e2e/out/<run>/D7.json`.

Requires: controller.

## D8 — NoDoubleBilling

Steps: Compare second-based GPU intervals with hourly UsageReport for the same resource IDs.

Acceptance threshold: **intersection of billed GPU IDs is empty**.

Evidence: interval and UsageReport exports. Result: `tests/e2e/out/<run>/D8.json`.

Requires: controller, meter.

## D9 — ExportParity

Steps: Export one closed period to CloudEvents, UsageReport and the AEP cost journal; compare totals and replay exports.

Acceptance threshold: **totals agree exactly; replay changes total by 0**.

Evidence: export IDs, totals and acknowledgements; AEP access requires separate authorization. Result: `tests/e2e/out/<run>/D9.json`.

Requires: controller, meter.
