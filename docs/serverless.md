# Serverless API and queue

`cmd/serverless` serves RunPod-compatible client and worker APIs on 8080, the
controller-only API on 8090, and health/Prometheus metrics on 8081. Run multiple
replicas against the same PostgreSQL database and S3 bucket. The worker protocol
and compatibility boundaries are in [runpod-compat.md](runpod-compat.md).

## Deployment

The platform chart creates Deployment, Service, TokenReview permission and an
Ingress NetworkPolicy. Set `serverless.ingress.enabled=true` to expose `/v2/`
on `ai.<domain>` (stand defaults: tenant-root, letsencrypt-prod). If the gateway
owns the host's ingress instead, add the same `/v2/` route there and keep this
ingress disabled. Never expose port 8090 to workload clusters.

Provision `serverless.secretName` through GitOps/External Secrets with:

- COZYAI_PG_DSN: platform database connection string.
- API-key peppers are mounted separately using `serverless.pepperSecret` (default
  `cozyai-key-pepper`, shared with gateway), at `/etc/cozyai/pepper`. Each file is
  one pepper ID, with `current` selecting the issuing ID. All IDs are accepted
  for verification during rotation. The former COZYAI_HMAC_SECRET/KEY_ID pair
  is replaced by this mounted keyring.
- COZYAI_WORKER_HMAC_SECRET: independent secret for endpoint worker-token hashes.
- COZYAI_WEBHOOK_SECRET: independent signing root; each secret at least 32 bytes.
- COZYAI_S3_ENDPOINT (HTTPS), COZYAI_S3_BUCKET, COZYAI_S3_REGION,
  AWS_ACCESS_KEY_ID, AWS_SECRET_ACCESS_KEY, optional AWS_SESSION_TOKEN.

S3 is optional only for workloads that fit inline. Configure bucket encryption
and a lifecycle rule longer than maximum job lifespan plus result retention;
it reclaims objects orphaned by crashes between S3 and PostgreSQL commits. The
adapter uses path-style S3 and SigV4. It never consumes a client-provided URL.

Startup applies checksummed migrations. Readiness checks Postgres; liveness is
independent. `--kubeconfig` supports development/CI; production uses in-cluster
credentials. Graceful termination stops maintenance and drains HTTP requests.

## Controller contract

Only the exact `system:serviceaccount:<namespace>:cozyai-controller` identity,
validated with TokenReview, can call the internal API. Public clients cannot
register endpoints or change configuration. Kubernetes ServerlessEndpoint and
UsagePolicy objects remain authoritative, including GitOps ownership; the
registry is a reconciled projection, not an independent settings database.

PUT `/internal/v1/endpoints/{id}`:

```json
{"tenant":"tenant-aicust1","maxAttempts":3,"executionTimeout":"10m","ttl":"30m","queueLimit":10000,"suspended":false,"workerToken":"<random endpoint token of at least 32 bytes>"}
```

The controller assigns a globally unique 14-character lowercase alphanumeric
id, creates the worker token Secret and injects the URLs documented above. Set
`suspendReason` to `usage` for a UsagePolicy stop (402) or `user` for spec.suspended
(409). Suspension preserves queued jobs, refuses new submissions/retries and
stops new leases; current leases can finish. DELETE removes the projection,
queue and partition after the controller stops its workers.

GET `.../{id}/queue` returns inQueue, inProgress, scalingQueue (excluding
low-priority), busyWorkers, stopWorkers, oldestQueuedAt and worker presence.
The controller calls `internal/controller/serverless.ReconcileWorkers` from its
leader-elected reconciliation loop after resolving the workload cluster and preparing the worker pod template. The library includes the HTTP queue client, Secret-based SDK environment templates, drain fencing and UID-preconditioned pod deletion. Desired workers are bounded
ceil((scalingQueue + inProgress)/jobsPerWorker). Pass all existing worker pods,
including starting pods, to prevent duplicate creation during cold start.

Before deleting an idle pod, POST `.../{id}/workers/{pod}/drain`. A 409 means a
lease/report is still active: skip deletion. A successful drain fences later
takes. Delete that specific pod, never blindly lower a Deployment's replicas.
`stopWorkers` is the explicit cancellation/timeout/refresh exception. Poll within
5s, use unique pod names and UID-preconditioned deletion in the workload cluster.
The library's Actions interface deliberately leaves ClusterResolver, pod
creation, leader election and meter labels to the workload controller.

## Queue guarantees

Postgres partitions jobs by endpoint. Claims use SKIP LOCKED, increment attempts,
and create a new opaque lease token. Heartbeats extend 60s leases. Expired leases
requeue until maxAttempts; execution timeouts end jobs. Terminal transitions are
conditional on ownership, attempt and unexpired lease. Completed results cannot
be overwritten by duplicate uploads. The default tenant open-job cap is 10000;
count/check/insert and retries are serialized per tenant. Use the same limit for
all projections of one tenant. Low-priority jobs use spare workers only.

Lifespan and result expiry are checked on reads and maintenance removes data.
Cancelled/timed-out attempt ids remain briefly available for stop propagation.
Per-endpoint polling does not scan another tenant's job partition. Claim and
maintenance operations are persistent across API restarts; NOTIFY support is
available in the store, while HTTP waits currently use bounded 200ms polling.

## Webhooks

The persistent outbox claims deliveries in Postgres. Failures retry after 10,
20, 40, 80 and 160 seconds, up to six attempts. Delivery is at least once;
receivers deduplicate X-CozyAI-Delivery (stable job id) together with their retry
workflow. Claim timeout is two minutes; HTTP timeout is ten seconds. Redirects
and non-public IPs are rejected at connection time to prevent SSRF/rebinding.

Provision a recipient's signing key as HMAC-SHA256(webhook root, tenant name),
using raw bytes. Verify X-CozyAI-Signature (`sha256=<hex>`) against HMAC-SHA256 of
`X-CozyAI-Timestamp + "." + raw body`, reject stale timestamps, and use a
constant-time comparison. The body has the same shape as `/status`.

## Validation

```sh
GOFLAGS=-p=2 nice -n 10 go test ./internal/serverless ./internal/controller/serverless
COZYAI_TEST_PG_DSN=... GOFLAGS=-p=2 nice -n 10 go test -run Postgres ./internal/store
```

CI runs PostgreSQL migrations/concurrent claims/crash recovery and real Python
SDK workers in three versions, directly as runner processes. It checks 100
jobs, sync/async results, streaming, cancellation and retry. No local Docker or
GPU is required. The SDK harness fakes only Kubernetes TokenReview and exercises
the production binary. Full J2 scale-to-zero and meter-accounting validation,
and B6's cross-tenant latency threshold, additionally require the integrated
workload controller and stand scenario; a unit test is not evidence for those.

## Shared client-key verification

Gateway and serverless use `internal/keymaterial` for expiry, revocation, CIDR,
tenant/resource restrictions and pepper rotation. Externally provisioned bearer
material is accepted; it need not start with `sk-cozy-`. An empty resource list
or an explicit `*` permits all otherwise-visible resources. Serverless still
checks Postgres on each request and fails closed on database failure.

Set `serverless.trustedProxyCIDRs` to the ingress peers (the gateway equivalent
is `gateway.config.trustedProxyCIDRs`). The chart passes this through
COZYAI_TRUSTED_PROXY_CIDRS. Both APIs walk X-Forwarded-For from the direct peer
back through explicitly trusted hops; headers from untrusted peers are ignored.
Worker tokens and webhook signing roots remain separate credentials.
