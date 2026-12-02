# RunPod serverless compatibility

Protocol review: 2026-12-02. The CI matrix installs the latest published `runpod`
(current inspected release **2.4.1**) and **2.3.0**, **2.2.1**. The artifact logs
record the actual installed latest version. This is queue endpoint compatibility;
RunPod's Pod management, load balancing and infrastructure APIs are out of scope.

Primary references:

- [Client requests and policies](https://docs.runpod.io/serverless/endpoints/send-requests).
- [Operation reference](https://docs.runpod.io/serverless/endpoints/operation-reference).
- SDK [2.4.1 modules](https://github.com/runpod/runpod-python/tree/v2.4.1/runpod/serverless/modules),
  [2.3.0 modules](https://github.com/runpod/runpod-python/tree/v2.3.0/runpod/serverless/modules),
  [2.2.1 modules](https://github.com/runpod/runpod-python/tree/v2.2.1/runpod/serverless/modules).
  Inspect `rp_job.py`, `rp_http.py`, `rp_ping.py`, `rp_handler.py`, and `worker_state.py`.

## Client wire format

All paths start `/v2/{endpointID}`. Authorization is the gateway API key; endpoint
visibility and allowlists are checked before accessing jobs.

| Method and suffix | Request / response |
|---|---|
| POST `/run` | `{input, webhook?, policy?}` → `{id,status:"IN_QUEUE"}` |
| POST `/runsync` | Same request; waits (default 90s, `wait` in milliseconds), returns current job |
| GET `/status/{id}` | `{id,status,output?,error?,delayTime?,executionTime?,workerId?}` |
| GET `/stream/{id}` | `{status,stream:[{output:...},...]}`; consumes available chunks |
| POST `/cancel/{id}` | Current job, normally `CANCELLED` |
| POST `/retry/{id}` | Same client id and input; only FAILED/TIMED_OUT → IN_QUEUE |
| GET `/health` | `jobs` counters and `workers` counters |
| POST `/purge-queue` | `{removed,status:"success"}`; running jobs survive |

Durations in responses are milliseconds. States are IN_QUEUE, IN_PROGRESS,
COMPLETED, FAILED, CANCELLED, TIMED_OUT. Output retains its JSON type. The SDK's
client streaming implementation expects the envelope above even though the
operation reference illustrates an array of chunks alone.

Policies accept executionTimeout (5s–7d), lowPriority, and ttl (10s–7d).
The lifespan begins at submission. Result retention is separate: the endpoint's
resultTTL, capped at one minute for runsync. Low-priority jobs do not wake workers.
Webhook bodies use the status response shape. Our signing/backoff extension is
specified in [serverless.md](serverless.md).

## Worker transport, derived from SDK source

The controller supplies a unique pod name as `RUNPOD_POD_ID`, the endpoint id as
`RUNPOD_ENDPOINT_ID`, and its endpoint token as `RUNPOD_AI_API_KEY`. SDK sessions
send that token in Authorization **without** a Bearer prefix; both forms work.
The worker must use public HTTPS URLs, never a management-cluster Service address.

For base `https://ai.<domain>/v2/{endpointID}`, inject these literal templates:

| Environment | Suffix |
|---|---|
| RUNPOD_WEBHOOK_GET_JOB | `/job-take/$ID?compat=1` |
| RUNPOD_WEBHOOK_POST_OUTPUT | `/job-done/$RUNPOD_POD_ID/$ID?compat=1` |
| RUNPOD_WEBHOOK_POST_STREAM | `/job-stream/$RUNPOD_POD_ID/$ID?compat=1` |
| RUNPOD_WEBHOOK_PING | `/ping/$RUNPOD_POD_ID?compat=1` |

GET_JOB substitutes `$ID` with the worker id; output/stream substitute `$ID` with
the received job id. The initial query string is essential: the SDK appends
`&job_in_progress`, `&batch_size`, and `&isStream`. Single take returns an object
with id/input; batch take replaces `/job-take/` with `/job-take-batch/` and expects
an array. No work returns 204 after a bounded long poll. Batch size is capped at 64.

Results are JSON **despite** Content-Type `application/x-www-form-urlencoded`.
`rp_http` posts `{output:...}`, `{error:...}`, and optional `stopPod:true`;
`X-Request-ID` identifies the SDK job. Generator chunks post `{output:...}` to
POST_STREAM; final POST_OUTPUT may contain an aggregate or an empty array.
We preserve that final output rather than silently enabling aggregate mode.

PING is GET with `job_id` (comma-separated running ids) and `runpod_version`.
Default interval is 10000ms; RUNPOD_PING_INTERVAL overrides it (integer seconds
internally). It runs in a separate process using a shared running-job snapshot.
Only reported, still-valid leases are extended. The SDK ignores ping response
bodies: a `jobsToStop` ping field alone cannot promise cancellation.

New SDKs derive GET `/job-stop/{worker}` from GET_JOB and consume
`{jobsToStop:[...]}` (204 means none). The API provides this long poll. A worker
still reporting a cancelled/timed-out job after 20s appears in `stopWorkers` for
controller deletion. This also covers handlers which cannot be interrupted and
SDKs without a stop channel. Controller polling must be at most 5s for B2.

Each take has a new opaque SDK job id, distinct from the stable client job id.
The database binds it to the attempt and worker. Thus late uploads cannot finish
a later lease, even if the same pod receives a retried job. User handlers must
not treat SDK job ids as globally stable idempotency keys; put an application
idempotency key in input when external side effects require one.

## Deliberate boundaries

Jobs are delivered at least once; external side effects are not exactly once.
The platform does not implement RunPod-specific S3 credential forwarding,
`/status?ttl=...` mutation, `/status-sync`, FlashBoot, or vendor rate-limit quotas.
The request ceiling is 20 MiB; stream chunks are limited to 1 MiB. Inputs/results
over 1 MiB are stored in platform S3. A missing S3 configuration rejects those
payloads rather than retaining them in API memory. The controller supplies
workers and billing labels; no customer code executes in this API process.
