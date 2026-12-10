# B: stage 1–2 acceptance scenarios

Authority: DESIGN v0.2.1 §3.7, §9 and §12. No threshold may be relaxed to obtain a pass.

Use run-owned fixtures in the allowed stand namespaces. Customer code runs only in its ComputePlane. Load and chaos run in cluster Jobs. A blocked prerequisite is not a pass. Preserve evidence before cleanup; never record credentials.

## B1 — RunPodSDK

Steps: Run unchanged Python SDK workers for 2.2.1, 2.3.0 and 2.4.1 in the customer ComputePlane; exercise run/status, runsync and streaming.

Acceptance threshold: **3 SDK versions; COMPLETED with exact output; all stream chunks retained**.

Evidence: versioned worker pod identity and API results. Result: `tests/e2e/out/<run>/B1.json`.

Requires: controller, serverless.

## B2 — CancelRetry

Steps: Cancel queued and running jobs; verify handler termination; fail a job and retry it.

Acceptance threshold: **running handler stops <=30s; cancelled jobs never complete; retry succeeds**.

Evidence: job states, pod/handler stop timestamps. Result: `tests/e2e/out/<run>/B2.json`.

Requires: controller, serverless.

## B3 — LeaseRecovery

Steps: Kill a worker during a job; wait for the lease to expire and a new worker to finish.

Acceptance threshold: **attempt count increases; exactly 1 terminal COMPLETED**.

Evidence: worker deletion, lease and terminal event history. Result: `tests/e2e/out/<run>/B3.json`.

Requires: controller, serverless.

## B4 — BusyWorkerDrain

Steps: Keep one handler busy while idle workers scale down.

Acceptance threshold: **0 busy worker deletions; busy job completes**.

Evidence: worker UIDs, lease and scale timeline. Result: `tests/e2e/out/<run>/B4.json`.

Requires: controller, serverless.

## B5 — RestartPersistence

Steps: Queue jobs and restart serverless API and controller; wait for completion.

Acceptance threshold: **0 lost jobs; 0 duplicate completion records**.

Evidence: submitted/terminal ID sets, rollout and DB event evidence. Result: `tests/e2e/out/<run>/B5.json`.

Requires: controller, serverless.

## B6 — QueueFairness

Steps: Measure customer 2 baseline dequeue latency; launch 10000 customer 1 jobs from an in-cluster Job and measure customer 2 again.

Acceptance threshold: **10000 jobs; customer 2 dequeue latency increase <=20%**.

Evidence: baseline and loaded latency distributions, Job logs. Result: `tests/e2e/out/<run>/B6.json`.

Requires: controller, serverless.

## B7 — WebhookRetry

Steps: Use a receiver which rejects the first delivery, then succeeds; verify HMAC signature and repeated delivery.

Acceptance threshold: **valid signature; >=2 attempts; stable job identity and terminal body**.

Evidence: receiver logs with signatures redacted. Result: `tests/e2e/out/<run>/B7.json`.

Requires: controller, serverless.
