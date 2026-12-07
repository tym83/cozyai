# Component contracts

Guardrails extension: `cmd/guardrails` serves authenticated mTLS
`POST :8090/internal/guardrails/v1/check` with the existing gateway
`{phase,tenant,model,body,strict?}` / `{action,body?}` contract. Phases additionally
include `retrieval`, `stream` (joined SSE fields) and `policy` (streamMillis).
`strict:true` disables both HTTP failure fallback and the service's nonprod
inspection fail-open behavior. Agent/MCP callers always set it. Service aliases:
`agent_prompt`, `external_egress`, `tool_arguments` scan as `pre`; `tool_result`
scans as `retrieval`; `agent_result` scans as `post`. These aliases always close
on failure, including callers omitting strict. `rag_grounding` is intentionally
unsupported: an injection decision is not proof of factual grounding, so this
service rejects that phase until a separate grounding checker is supplied.
Tenant/model are gateway-authenticated routing identities. `AIGuardrails` is
the tenant-local GitOps binding; missing/duplicate bindings deny. The service
owns `content_logs`, `content_log_keys`, `guardrail_audit_outbox`; gateway may
append failure audit rows only. The content-key reconciler owns the AISystem
`ai.aenix.io/content-key` finalizer and destruction tombstones. AISystem's
contentLogging remains its source of truth. See [guardrails](guardrails.md)
for the approval envelope, streaming limits, lifecycle and deployment contract.

This document fixes the boundaries between the components of cozyai: which binary does what, who owns which Kubernetes fields and database tables, how components talk to each other, and how everything is declared from Git. Implementations follow it; a change to a contract changes this document in the same pull request. The design rationale is in DESIGN.md (sections in parentheses).

## 1. Placement and principles

- The management cluster runs only platform services in the namespace `cozy-ai`: controller, gateway, serverless API, meter, sandbox API, the platform Postgres (CNPG, synchronous replica) and Valkey. Customer code, models, adapters and documents never run there (§3.2). The only workloads outside `cozy-ai` on the management cluster are provider model endpoints in the provider tenant (`tenant-aiprov`).
- Everything that executes customer input runs in a **workload cluster**: the tenant's ComputePlane (GPU cloud) or an AEP application cluster (enterprise). Code obtains a workload cluster only through `internal/workload.ClusterResolver`; there is no fallback to the management cluster.
- Every setting is a Kubernetes object; Postgres holds only runtime state (section 4).
- Every reconciler and every scaler runs with leader election; HTTP services run several replicas and keep shared state in Postgres or Valkey (sandbox sessions use workload SandboxClaims and coordination Leases), never in process memory beyond caches.
- Money is a decimal string in APIs and CRDs and `numeric(24,9)` in Postgres, never a float. Times are RFC 3339 UTC.

## 2. Binaries and packages

| Binary | Package root | Runs in | Responsibility |
|---|---|---|---|
| `cmd/controller` | `internal/controller/...` | management cluster, `cozy-ai`, leader-elected | Reconcilers for `Model`/`ClusterModel` (download, scan, digest, AI-BOM jobs in the workload cluster or provider tenant), `ModelApproval` validity, `InferenceEndpoint`, `ServerlessEndpoint`, `GPUPod`, `GPUPodTemplate` resolution, `NetworkVolume`, `SandboxPool`, `APIKey` (projection into the key store), `GPUClass` shim → Kueue objects; installs the workload service set (Kueue, meter agent, GPU simulation on the stand) into workload clusters through remote Flux HelmReleases; the **scaler** (endpoint activation and scale to zero, serverless worker sizing). |
| `cmd/gateway` | `internal/gateway/...` | management cluster, several replicas | OpenAI-compatible API at `https://ai.<domain>/v1`; key authentication from a Postgres-backed cache; rate limits, concurrency and budget reservation in Valkey; routing by revision weights; activation requests; token accounting into a local journal and `usage_events`; key admin API. |
| `cmd/serverless` | `internal/serverless/...` | management cluster, several replicas | RunPod-compatible client API (`/v2/<id>/run`, `/runsync`, `/status`, `/stream`, `/cancel`, `/retry`, `/health`, `/purge-queue`) and worker protocol (job take, output, stream, ping); owns `serverless_jobs`; lease expiry and timeouts; webhooks; queue depth for the scaler. |
| `cmd/meter` | `internal/meter/...` | management cluster, leader-elected for evaluation, several replicas for ingest | Interval ingest from agents; pricing by `RateCard`; balances and the ledger; `UsagePolicy` evaluation and suspension; admission checks; export (CloudEvents, REST) with watermarks; daily reconciliation. |
| `cmd/meter-agent` | `internal/meteragent/...` | every workload cluster, installed by the controller | Puts finalizer `ai.aenix.io/meter` on billable pods, captures interval start, checkpoints and end, pushes them to the meter; removes the finalizer only after the end is acknowledged, or after 10 minutes of meter unavailability with an alert. |
| `cmd/pod-access` | `internal/podaccess` | management cluster, several replicas | Shared TLS/SNI TCP and SSH routing plus tenant-authenticated browser terminals; exec targets only workload container `workload`, audited by session. |
| `cmd/sandbox-api` | `internal/sandboxapi/...` | management cluster, several replicas | Sandbox API (create, exec, write and read files, delete) authenticated by API key, per-sandbox tokens, claims against agent-sandbox warm pools in the workload cluster. |

Shared packages; any binary may import them, they import no `cmd`/component package:

| Package | Content |
|---|---|
| `api/v1alpha1` | CRD types, well-known labels, annotations, finalizers, condition types and reasons. |
| `internal/store` | Schema migrations, migration runner, repository interfaces and their Postgres implementations (each implementation lives next to the interface it implements and is written by the owning component's agent). |
| `internal/usage` | Usage-event types and CloudEvents envelope; JSON Schema in `docs/usage-events.schema.json`. |
| `internal/audit` | Metadata-only aep.audit/v1 client with durable per-replica spool and retry to AEP audit-forwarder `/cozyai`. |
| `internal/enterprise` | Tenant inventory, shadow-AI discovery and EU/bank exports; reads Kubernetes and optionally attribution columns from usage/key tables. |
| `internal/workload` | `ClusterResolver` and its fake. |
| `internal/sandbox` | Shared agent-sandbox GVKs, runtime annotation names and resource accounting used by controller and sandbox API. |
| `internal/controller/core` | Shared controller options, object helpers and meter admission client; sandbox API may reuse the admission protocol and suspension rule. |
| `internal/version`, `internal/stub` | Build version; placeholder main used until a binary is implemented. |

Components never import each other's `internal/<component>` packages. Cross-component calls go through the HTTP APIs in section 6, Kubernetes objects, or tables the caller is allowed to read (section 4).

## 3. Kubernetes ownership (§3.6)

Flux (or Argo CD) owns every `ai.aenix.io` object and its `spec`, either rendered by a thin Cozystack application chart or applied from a Git repository. Nobody else writes `spec`, with the exceptions in the table. Everything the controller creates in workload clusters is applied with server-side apply, field manager `cozyai-controller` (`v1alpha1.FieldManagerController`), and is a derived object: manual edits are overwritten, not treated as drift.

| Object / field | Writer | Notes |
|---|---|---|
| `spec` of all kinds | Flux / Argo CD / the public API for objects without `ai.aenix.io/managed-by: gitops` | Public API writes Kubernetes objects, not tables. |
| `spec.suspended` | the customer (form, API, Git) | User switch; never set by the platform. |
| `status` of all kinds except `UsagePolicy` | controller | `observedGeneration` and `conditions` always set. |
| `UsagePolicy.status` | meter (field manager `cozyai-meter`) | |
| annotation `ai.aenix.io/usage-suspended` on `InferenceEndpoint`, `ServerlessEndpoint`, `GPUPod`, `SandboxPool` | meter | Value `Blocked` or `Suspended`; removed on resume. The controller acts on it exactly as on `spec.suspended`, with condition `Suspended` reason `UsagePolicy`. |
| `ModelApproval` objects | AEP change service (enterprise); controller from the provider policy (GPU cloud) | Spec immutable; tenants cannot write. |
| `UsagePolicy`, `RateCard`, `GPUClass`, `GPUPodTemplate` | provider, billing, AEP operator | Tenants read only. |
| Finalizer `ai.aenix.io/meter` on billable pods in workload clusters | meter agent | Pods carry label `ai.aenix.io/billable=true`, set by the controller. |
| Finalizer `ai.aenix.io/apikey` on `APIKey` | controller | Deletion revokes the key first. |
| Replica counts, pod deletion, endpoint wake and sleep | controller (scaler) only | The chart never sets replicas, so an upgrade neither wakes sleeping endpoints nor stops running ones. |
| Leases `cozyai-activate-*` in `cozy-ai` | gateway creates, controller deletes | Section 7. |

Labels set by the controller on every workload object: `ai.aenix.io/managed=true`, `ai.aenix.io/tenant=<tenant namespace>`, `ai.aenix.io/product=<usage product>`, and where applicable `ai.aenix.io/endpoint`, `ai.aenix.io/revision`, `ai.aenix.io/template-id`, `ai.aenix.io/template-version`. The meter agent copies them into intervals.

Endpoint states follow §4.3 exactly: `Pending → Loading → Ready ↔ Scaling → Idle → Activating → Ready`, `Failed` with reason `NoCapacity | QuotaExceeded | ImagePull | ModelLoad | Unapproved`. Suspension does not add a state: a suspended endpoint is `Idle` with condition `Suspended=True`.

### 3.1 GPUPod template catalog

The provider catalog is ConfigMap `cozyai-gpupod-templates` in the controller
namespace, with `templates.yaml` holding a list of `GPUPodTemplateSpec` entries.
Existing cluster-scoped `GPUPodTemplate` CRs override matching id/version entries;
no additional catalog CRD is required. Images are pinned by digest. Versions are
immutable catalog identities: retain old entries for restart and publish a new
version for changes. The controller records a selected version in GPUPod status
before creating its Pod. Workload resources carry template id/version labels.

## 4. Database ownership

The platform database contains runtime state only: usage, intervals, the job queue, balances, key hashes and export progress. No setting lives only in the database. Where a row mirrors configuration (a GitOps key, a credit limit), the Kubernetes object is the source and the row is a projection rewritten from it.

| Table | Writer | Readers | Notes |
|---|---|---|---|
| `api_keys` | gateway admin API (`source='api'`); controller APIKey reconciler (`source='gitops'`, `k8s_ref` set) | gateway, serverless API, sandbox API (read-only authentication) | HMAC-SHA-256 only. Every change notifies channel `cozyai_api_keys` with the key id. The admin API refuses to modify `gitops` rows (409). |
| `usage_events` | gateway | meter | Batch insert from the gateway journal, `ON CONFLICT (request_id) DO NOTHING`. |
| `usage_intervals` | meter (ingest from agents) | meter | Upsert by `id`; ignore lower `sequence`; never reopen a closed interval; writers set `updated_at = now()` on every change. |
| `serverless_jobs`, `serverless_job_stream`, `serverless_workers`, `serverless_endpoints` | serverless API | serverless API | `cozyai_ensure_job_partition(endpoint_id)` before the first job of an endpoint. |
| `balances`, `balance_updates` | meter | meter | `credit_limit` is a projection of `UsagePolicy.spec.creditLimit`. Ledger keys: caller-supplied for top-ups; `charge/<interval id>/<period end RFC 3339>` and `charge/tokens/<request id>` for charges. |
| `export_watermarks` | meter exporters | meter | Forward only. |

Schema changes are new numbered migrations in `internal/store/migrations` (`NNNN_name.sql`), never edits of released ones (checksummed). Expand first, contract in a later release. A migration that cannot run in a transaction starts with `-- cozyai:no-transaction` and must be idempotent. Every binary that uses the database calls `store.Migrate` at start; `ErrDatabaseAhead` is logged and ignored, because older binaries work against an expanded schema.

## 5. GitOps (§3.7)

- **Read-only marker.** An object with annotation `ai.aenix.io/managed-by: gitops` (`v1alpha1.AnnotationManagedBy`, value `ManagedByGitOps`) is shown read-only by the portal and the public API. Any write through the public API returns `409 Conflict` with body `{"error":{"code":"managed_by_gitops","message":"<kind> <ns>/<name> is managed from Git; change it in the repository"}}`. Objects without the annotation are writable from the UI.
- **Export.** Every object created in the UI can be exported as a manifest (`cozyai export`, public API `GET .../<kind>/<name>?format=manifest`) stripped of `status`, `uid`, `resourceVersion` and managed fields; applying it from Git and adding the annotation hands the object to Git.
- **Keys.** `APIKey` declares a key without material. With `secretTarget` the controller generates the key once, writes it only into the target Secret (management cluster: the APIKey namespace only; `cluster: workload`: the tenant's workload cluster), stores the HMAC and sets `status.keyID` and `status.prefix`. If the target Secret is lost, a new key is generated and the old one revoked. With `externalSecretRef` the controller hashes the material from that Secret and re-hashes on change. Keys created through the API exist only in `api_keys` and export as `APIKey` manifests without material (with `secretTarget` left for the user to fill).
- **Reproducibility.** Deleting a tenant namespace and re-applying its manifests restores every object; `secretTarget` keys are issued anew.

## 6. Internal and external APIs

Ports in every binary: `:8080` public API (behind ingress), `:8090` internal API (NetworkPolicy: only from `cozy-ai`, and from workload clusters where stated), `:8081` `/healthz`, `/readyz`, `/metrics`. Internal calls authenticate with the caller's ServiceAccount token (TokenReview) unless stated otherwise. JSON bodies, errors as `{"error":{"code":"...","message":"..."}}`.

### 6.1 Gateway

- Public: `/v1/chat/completions`, `/v1/completions`, `/v1/responses`, `/v1/embeddings`, `/v1/rerank`, `/v1/audio/transcriptions`, `/v1/models`, `/v1/files`, `/v1/batches`. Keys: `Authorization: Bearer sk-cozy-<prefix>_<secret>`; `prefix` is 8 characters `[a-z0-9]`, the secret 32 random bytes in base62; the database stores `HMAC-SHA-256(hmac_secret[hmac_key_id], full key)`.
- Key admin (public API surface, `:8080/admin/v1/keys`): `POST` creates a `source='api'` key and returns it once; `GET` lists without material; `DELETE` revokes; `GET /admin/v1/keys/{id}?format=manifest` exports. Writes to `gitops` keys return 409 `managed_by_gitops`.
- Error mapping (stable codes, the gateway owns it):

| Condition | HTTP | `error.code` |
|---|---|---|
| unknown or revoked key | 401 | `invalid_api_key` |
| model not allowed for the key, or not visible | 403 / 404 | `model_not_allowed` / `model_not_found` |
| endpoint `Failed/Unapproved` | 403 | `model_not_approved` |
| rate or token limit | 429 + `Retry-After` | `rate_limit_exceeded` |
| endpoint `Failed/QuotaExceeded` | 429 | `quota_exceeded` |
| endpoint `Failed/NoCapacity` | 503 + `Retry-After` | `no_capacity` |
| activation not finished within the wait (default 120 s) | 503 + `Retry-After` | `model_activating` |
| endpoint `Failed/ImagePull` or `ModelLoad` | 502 | `model_unavailable` |
| endpoint suspended by the user | 409 | `endpoint_suspended` |
| tenant `Blocked` or `Suspended` by its UsagePolicy, or key budget exhausted | 402 | `insufficient_balance` / `budget_exceeded` |

### 6.2 Serverless

- Client API on `:8080` under `/v2/{endpointID}/...`, RunPod-compatible. `endpointID` is `ServerlessEndpoint.status.endpointID` (assigned once by the controller: 14 characters `[a-z0-9]`, globally unique).
- Worker protocol: the controller injects into each worker pod `RUNPOD_ENDPOINT_ID`, `RUNPOD_POD_ID` (the pod name, used as worker id), `RUNPOD_AI_API_KEY` (a per-endpoint worker token, from a Secret in the workload cluster; the serverless API stores only its HMAC), `RUNPOD_WEBHOOK_GET_JOB`, `RUNPOD_WEBHOOK_POST_OUTPUT`, `RUNPOD_WEBHOOK_POST_STREAM`, `RUNPOD_WEBHOOK_PING` pointing at the serverless API. The worker endpoints use public HTTPS at `https://ai.<domain>/v2/{endpointID}/...`, authenticated by the per-endpoint worker token; no cross-cluster pod-network route is assumed. See [runpod-compat.md](runpod-compat.md) for the exact SDK URL templates.
- Internal, for the scaler: `GET :8090/internal/v1/endpoints/{endpointID}/queue` → `{"inQueue":12,"inProgress":3,"busyWorkers":["pod-a","pod-b","pod-c"],"oldestQueuedAt":"..."}`. The response also includes `scalingQueue`, `workers` and `stopWorkers`. Before idle deletion the scaler calls `POST .../{endpointID}/workers/{workerID}/drain`; 409 means busy, 200 fences future job takes. It deletes specific idle pods only after successful drain. `stopWorkers` requests cancellation/timeout or refresh deletion. Sizing lives in `internal/controller/serverless` and is called by the leader-elected controller.
- Internal, for the controller: `PUT :8090/internal/v1/endpoints/{endpointID}` with `{"tenant":"...","maxAttempts":3,"executionTimeout":"10m","ttl":"30m","suspended":false}` registers or updates an endpoint and creates its partition; `DELETE` removes it after the queue is purged. Registration additionally requires `workerToken` (at least 32 random bytes), and accepts `queueLimit` and `suspendReason` (`user` or `usage`). Only the controller ServiceAccount may register projections; public clients cannot mutate configuration. Suspended endpoints refuse `/run` and `/retry` with 402 or 409 as in 6.1.

### 6.3 Meter

- Agent ingest, from workload clusters: `POST :8090/internal/v1/intervals` with a JSON array of `usage.IntervalUsage` → `{"acked":["<intervalId>#<sequence>", ...]}`. Authenticated by a per-cluster bearer token that the controller creates in the workload cluster (Secret `cozyai-meter-agent` in namespace `cozy-ai-system`) and whose HMAC it registers with the meter. The agent removes a finalizer only after the closing state is acked.
- Admission, for controller, serverless and sandbox API: `POST :8090/internal/v1/admission` with `{"tenant":"...","product":"gpu-pod","gpuClass":"h100","gpuCount":1,"capacityClass":"on-demand","cpuMillis":0,"memoryBytes":0}` → `{"allowed":false,"reason":"MinStartBalance","pricePerHour":"2.400000000","available":"1.100000000"}`. Reasons: `MinStartBalance`, `Blocked`, `Suspended`, `NoRateCard`.
- Balance API for external billing (public, `:8080/v1/billing`, OIDC client credentials with role `billing`): `POST /balance-updates` `{"idempotencyKey","tenant","kind","amount","currency","source","reference"}` → the new balance; the same key with the same body returns 200, with a different body 409. `GET /balances/{tenant}`. There is no credit-limit endpoint: credit limits come from `UsagePolicy`.
- Export (public, role `billing`): `GET /v1/usage/export?consumer=<c>&stream=tokens|intervals&limit=1000` returns `{"events":[CloudEvent...],"next":{"at":"...","id":"..."}}` priced with `pricing`; `POST /v1/usage/export/ack` `{"consumer","stream","at","id"}` advances the watermark. Exports only return rows older than 60 seconds, so that transactions committing out of order are never skipped.

### 6.4 Sandbox API

Public `:8080/v1/sandboxes`, authenticated with an API key; each created sandbox gets its own token accepted only for that sandbox. It claims sandboxes from the tenant's `SandboxPool` in the workload cluster through the resolver and calls admission (6.3) before claiming.

See [Sandbox API and operations](sandbox.md) for request/response schemas. Runtime sessions are agent-sandbox v1beta1 SandboxClaims (`spec.warmPoolRef`); only token hashes are persisted. The public HTTPS path `/internal/sandbox/admission/{tenant}/{token}` receives workload API server AdmissionReviews and enforces per-pool pod creation rate using management Leases. It requires a generated per-tenant webhook token; no pod-network access is used. This path and `/v1/sandboxes` route to sandbox-api port 8080. Bootstrap must install agent-sandbox v1.0.12 core and extensions.

## 7. Activation and scale to zero

1. A gateway replica receiving a request for an `Idle` endpoint (or one whose routing is drained) creates the Lease `cozyai-activate-<first 16 hex of sha256("<ns>/<name>")>` in `cozy-ai` with label `ai.aenix.io/activation=true`, annotation `ai.aenix.io/endpoint=<ns>/<name>`, `holderIdentity=<gateway pod>`, `leaseDurationSeconds=30`, and renews it while it has waiting requests. `AlreadyExists` means another replica already asked; it just waits. An expired Lease (renewTime + duration in the past) is taken over with an optimistic update.
2. The controller watches activation Leases. It moves the endpoint to `Activating`, sets replicas to `max(1, minReplicas)` (or refuses with `Failed/NoCapacity` or `Failed/QuotaExceeded`, which the gateway maps per 6.1), and deletes the Lease once the endpoint is `Ready` or `Failed`.
3. Waiting requests sit in a bounded per-endpoint queue in each gateway replica (default 120 s); the gateway learns readiness by watching `InferenceEndpoint.status`.
4. Scale to zero: the scaler reads `last` and `inflight` from Valkey (section 8). When `now - last > idleTimeout` and in-flight is 0, it sets `draining`, waits until in-flight stays 0 for one probe interval, sets replicas to 0 and moves the endpoint to `Idle`. A request arriving while draining triggers activation, which cancels the scale-down.
5. Serverless workers: `desired = clamp(ceil((scalingQueue + inProgress) / jobsPerWorker), minWorkers, maxWorkers)`; workers idle longer than `idleTimeout` and not busy are deleted by name.

## 8. Valkey key layout

All keys start with `cozyai:` and use hash tags so that one entity's keys live in one slot. Valkey holds counters and short-lived coordination only; losing it degrades limits to per-replica `limit/N` and never loses usage.

| Key | Type | TTL | Writer | Meaning |
|---|---|---|---|---|
| `cozyai:rl:{k:<keyID>}:rpm:<unix minute>` | int | 120 s | gateway | Requests in the minute (`INCR`). |
| `cozyai:rl:{k:<keyID>}:tpm:<unix minute>` | int | 120 s | gateway | Tokens reserved in the minute: `INCRBY input + max_tokens` on admission, `DECRBY` the unused remainder on completion. |
| `cozyai:rl:{t:<tenant>}:rpm:<unix minute>` / `:tpm:<unix minute>` | int | 120 s | gateway | Same, tenant-wide. |
| `cozyai:cc:{k:<keyID>}` | hash replica → count | none | gateway | In-flight requests per key; a replica's field is dropped when its heartbeat expires. |
| `cozyai:gw:<replica>:alive` | string | 15 s | gateway | Replica heartbeat, refreshed every 5 s. |
| `cozyai:budget:{k:<keyID>}:<period start>` | int, nano currency units | period + 1 day | meter `SET` from Postgres on each evaluation; gateway `INCRBY` priced cost on completion | Spend in the period. |
| `cozyai:budget:{k:<keyID>}:reserved` | hash replica → nano units | none | gateway | Outstanding reservations of running requests. |
| `cozyai:ep:{e:<ns>/<name>}:last` | int, unix ms | none | gateway | Last request start or finish. |
| `cozyai:ep:{e:<ns>/<name>}:inflight` | hash replica → count | none | gateway | Requests in flight per replica. |
| `cozyai:ep:{e:<ns>/<name>}:draining` | string | 5 min | scaler | Gateway stops routing new requests and activates instead. |

The documented overshoot: at most one request per gateway replica beyond a limit, and budget overspend bounded by one request per replica plus events still in gateway journals.

## 9. Usage pipeline

- Gateway: one `usage.TokenUsage` per request that reached a model, written to a local journal (emptyDir with a spare PVC) and batch-inserted into `usage_events`; the journal is replayed after a crash. Refused requests are not usage.
- Meter agent: `usage.IntervalUsage` states on start, every 60 s (configurable) and at the end, with ids `<podUID>/<restartCount>`; pushed through 6.3.
- Meter: prices every second with the `RateCard` of the series in effect at that second (greatest `effectiveFrom <= t`), charges the ledger idempotently, evaluates `UsagePolicy` (thresholds, hysteresis), writes its status and the suspension annotation, and exports events matching `docs/usage-events.schema.json`.
- Suspension order (§9.5): first admission is refused (gateway, serverless `/run`, admission API), then the controller stops workloads; resume in reverse.

## 10. Meter deployment additions

The public agent endpoint is **`POST https://ai.<domain>/internal/meter/v1/intervals`**,
replacing the internal-only address in 6.3. The ingress routes this **exact path**
to the meter's internal service port. No other internal endpoint is exposed.
Besides the interval array, it accepts `{ "intervals": [...], "lifecycle": [...] }`
so the same authenticated route transports independent API-server Events.
Acknowledgement of an envelope includes durable storage of its lifecycle entries.

Per-cluster credentials are Kubernetes Secrets in `cozy-ai`, labelled
`ai.aenix.io/meter-credential=true`, with data keys `cluster`, `tenant` and
`tokenHMAC` (lowercase hexadecimal HMAC-SHA256 of the complete token, using the
meter's `COZYAI_METER_HMAC_KEY`). The workload Secret remains
`cozyai-meter-agent` in `cozy-ai-system`, key `token`. The provider/controller
registers the management Secret; there is no unauthenticated registration API.
Revoking or changing a Secret takes effect on the next request. Cluster and tenant
attribution are verified before any interval in a batch is written.

Public billing requests use TokenReview-validated OIDC tokens with group `billing`
(configurable). The API server must trust the provider's OIDC issuer; arbitrary
JWTs or forwarded identity headers are not accepted. Internal admission accepts
only explicitly configured platform ServiceAccount usernames. Configuration is
supplied through chart values, Secrets, UsagePolicies and immutable RateCards.
No API modifies these settings or credit limits.

Meter extensions:

- `GET /v1/usage/report?tenant=...&from=...&to=...`: priced breakdown; `format=aep`
  returns AEP cost ledger rows, `format=usagereport` returns a billing.aenix.io
  UsageReport envelope. `POST` to the same period freezes it (at least 60 seconds
  after its end); late charges are ledger adjustments, never report mutations.
- `GET /v1/usage/reconciliations?cluster=...`: stored reconciliation reports.
- Optional TLS admission webhook `/validate-workload` on port 9443 checks CREATE
  and spec changes of GPUPod, ServerlessEndpoint, InferenceEndpoint and SandboxPool.
  Metadata/status updates and suspension remain possible. The controller must
  also call the admission API before recreating or scaling workloads.
- `reconciled-later` is an additional interval `endSource` used after the ten-minute
  finalizer safety valve.
- `/metrics` is on port 8082, health and readiness on 8081.

`Blocked` is an admission-only state: it does **not** project a stop annotation
onto existing workloads. `Suspended` projects `ai.aenix.io/usage-suspended`.
The controller owns product-specific stopping and writes `Suspended=True` with
reason `UsagePolicy` when complete. This narrows the earlier section 3 annotation
wording to preserve the distinction between block-new and suspend. Resume removes
the annotation before admission state is released; `spec.suspended` is untouched.

Sandbox assignment adds controller-owned annotation `ai.aenix.io/issued-at` with
an RFC3339 millisecond timestamp. The active sandbox interval starts there, and a
preceding warm interval (`<UID>/<restartCount>/warm`) ends at exactly that instant.
Warm-node intervals use `<UID>/<reservationEpoch>` when a node leaves and later
re-enters the warm pool; completed reservations are never reopened.
## 11. Gateway implementation additions

- `InferenceEndpoint.status.revisions[].serviceURL` is the reachable address of
  that revision. The controller supplies it for every weighted or shadow
  revision. A single-revision endpoint may use `status.serviceURL`; a gateway
  must not silently route a multi-revision endpoint through one shared URL.
- Gateway file and batch runtime state lives in `gateway_files`,
  `gateway_batches`, and `gateway_batch_results`. Gateway is their writer.
  `store.BatchQueue` is the producer subset of `store.Jobs`: the gateway may
  enqueue batch envelopes, observe results and request cancellation. Serverless
  remains the sole owner of worker leasing, execution, expiry and retries.
- The configured batch worker endpoint receives `kind: cozyai.batch/v1`, batch
  ID, tenant, input file ID, route and attribution. See `docs/gateway.md` for the
  envelope/result contract. Queue handoff is retried with the batch UUID as the
  job ID, so restart does not create another job.
- The public meter ingest URL is `/internal/meter/v1/intervals` on `ai.<domain>`.
  The gateway Ingress sends only this exact path to meter port 8090. Meter must
  serve this alias with the same per-cluster authentication as its internal
  `/internal/v1/intervals` route; no other meter-internal route is exposed.
- OIDC inference accepts a JWT with the configured issuer and audience and
  derives tenant membership from verified groups. `X-Tenant` selects among
  memberships; it never grants membership. Key administration uses TokenReview
  or OIDC followed by SubjectAccessReview for `apikeys.ai.aenix.io` in that
  namespace. OIDC user calls are attributed to their subject, not a shared key.

## 12. Controller inference transport

Tenant revision `serviceURL` values are HTTPS workload Ingress addresses. A
controller-created endpoint proxy authenticates requests before forwarding them
to the model engine. The gateway reads `cozyai-backend-<endpointUID>` in the
platform namespace and sends its `token` only over HTTPS. Per-endpoint Roles
allow only GET of that named Secret, never workload kubeconfigs. The controller
owns token projection, Ingresses and cleanup. Provider revision Services remain
internal to management and admit only gateway pods.

`POST /v1/predict` is the tensor-inference extension for Triton backends. The
request contains `model` (the published gateway name) and Triton V2 JSON
`inputs`/optional `outputs`/`parameters`. Gateway selects the revision and forwards
to `/v2/models/<published-name>/infer`, removing its `model` selector. The Triton
repository model name must match the published name. Tensor responses are
returned unchanged; token counts are zero and compute is billed by meter-agent
intervals. RPM/concurrency/admission and model visibility checks still apply.

## 13. GPUPod access

The provider runs one shared access gateway (`cmd/pod-access`); individual GPUPods
receive no public LoadBalancer or SSH sidecar. TCP status URLs use
`tls://<GPUPod UID>-<port>.<tcpDomain>:<sharedPort>` and SNI routing. SSH usernames
are `<tenant namespace>/<GPUPod name>` and authenticate against `spec.sshPublicKeys`.
Both TCP and exec use the resolved workload Kubernetes API, never direct Pod IPs.

Browser terminals connect to `/v1/gpupods/{tenant}/{name}/terminal` over WebSocket.
TokenReview authenticates management identity; SubjectAccessReview checks `create`
on `ai.aenix.io/gpupods/exec` for the exact tenant/name. Origin checking is mandatory.
Credentials travel only in a non-echoed WebSocket protocol header, not URLs. SSH
and web exec select only container `workload`. Sessions have structured audit
start/end events and periodic revocation checks. See [pod access](pod-access.md)
for the complete wire protocol, deployment, RBAC and audit retention contract.

## 14. Enterprise evaluation and allocation

`AISystem`, immutable `Evaluation` and `EvaluationSchedule` are namespaced in
`tenant-<org>-<tier>`. `internal/controller/aisystem.Setup(mgr, core.Options)`
registers all three reconcilers. Evaluations execute Jobs only through the
workload resolver, using the tier-local gateway/S3 credential Secret. Numeric
results come from successful Job pod termination messages; samples stay in the
workload cluster. The image is supplied by digest. Suites require S3 version ID
and SHA-256. Golden/RAG judges require a single-revision pinned gateway endpoint.

The schedule controller creates unstructured AEP `ChangeRequest` objects in
`tenant-<org>` for `model-rollback`; AEP owns authorization and weight changes.
It never writes approvals. Its desired payload contains `namespace`, `endpoint`,
`revision`, `digest`, `evaluation`, `baselineEvaluation`. See
[enterprise.md](enterprise.md) for comparisons, source contracts and exports.

Inventory may read **only attribution** from `api_keys` and `usage_events` for
API-issued keys and observed shadow AI. It never reads key hashes/material and
never writes either table. The export CLI uses Kubernetes RBAC and an optional
read-only database credential; no public unauthenticated export is introduced.

New meter route: `GET /v1/usage/allocation`, existing billing role or configured
internal SA token. Query fields: organization, tier, cluster, gpuClass,
resourceId, from, to, amount, currency, rateCard, capacityGPUSeconds. Returns
`cost.Row[]` distributing the AEP source charge by GPU-seconds, with idle rows
marked Unallocated and `ai.aenix.io/allocation=true`. These replace the source
capacity allocation and never add a charge. Existing routes are unchanged.
The feed retains AEP currency; consumers must reject mismatched currencies.

Remote evaluation NetworkPolicies grant only the evaluation pod selector
access to the chosen endpoint/revision in the same namespace; endpoint policies
otherwise remain gateway-only. Evaluation deletion removes this policy with
the Job. Runner pods themselves satisfy the restricted pod security profile.

### Agent governance extension (K15–K17)

`internal/gateway/agents` is a gateway module, entered after existing key/OIDC
validation at `/v1/agents/{policy}/tools/call` and `/chat/completions` (POST).
`AgentPolicy` and `MCPServer` specs are security-operator-owned GitOps objects;
the gateway reads them directly, with no cached authorization. It exposes no
configuration write API. APIKey material and ownership remain gateway-owned.

Agent permissions intersect the authenticated key binding and exact registry
tool allowlist. `AgentPolicy.spec.suspended` fences subsequent dispatches.
Per-agent shared rate state lives in Valkey; no configuration lives there.
On-behalf-of tokens come from the bank STS via RFC 8693. DLP uses the existing
Hook with additional phases documented in `docs/agents.md`; errors fail closed.
Audit uses the shared `internal/audit` durable `aep.audit/v1` client, preserving
received/dispatch/completed metadata without payloads. External model attempts
require both an allowed classification and a fresh DLP check.

`EvaluationSuite.engine` optionally selects `garak` or `pyrit` for safety suites.
Existing EvaluationSchedule/Evaluation ownership and leader election are unchanged.
The AISystem reconciler selects `core.Options.Images.RedTeam` for these Jobs,
requires a pinned digest, runs them in the resolved workload cluster, and collects
numeric `failure_rate`/`attempts` from their termination messages. No new reconciler
registration or competing status writer is introduced.

`APIKey.spec.agentPolicy` is projected into `api_keys.agent_policy` by the existing
key writer (migration 0006). Nonempty bindings cannot be detached/reassigned;
policy deletion never turns an agent key into an ordinary inference key.
Agent API-key requests require an exact binding; OIDC users retain their verified
subject bindings. Tenant UsagePolicy suspension applies to both agent routes.

`EvaluationSchedule.spec.mode: monitor` runs periodic safety checks without a
canary or baseline, in the organization base/nonprod/prod namespace. The absolute
`maxFailurePercent` ceiling controls its Healthy condition; a failed report
does not stop future runs and never creates a rollback request. Default canary
mode retains the existing production rollback contract.
## Enterprise identity (K6/K7)

`internal/identity` is shared by gateway and serverless; neither imports another
component's implementation. Corporate issuer/group/MFA policy and exact SPIFFE
bindings come from the `cozyai-identity` ConfigMap. Verified identities are projected
into the same authorization/limits path as API keys, with issuer-scoped IDs.
Certificate headers never authenticate a request. Direct mTLS requires TLS
passthrough. Worker tokens and controller TokenReview remain independent.

Keycloak is the directory authority for SCIM users/groups; realm configuration is
reconciled from Kubernetes, not stored in the platform runtime database. External
KMS credentials stay in Secrets. OpenBao initialization and recovery are bank-owned.
PAM's gateway endpoint mints only named, pre-authorized ServiceAccount credentials
for a recording proxy, after synchronous approval/recording/audit acknowledgements.
See `docs/identity.md` for the lifecycle and trust boundaries.

## Workload bootstrap and GitOps helpers

Provider-owned ConfigMaps in `cozy-ai`, named after the tenant and labelled
`ai.aenix.io/bootstrap=true`, declare pinned workload charts and GPU budgets.
The controller owns their `ai.aenix.io/bootstrap-state` annotation and bootstrap
finalizer. See [bootstrap.md](bootstrap.md) for enrollment, readiness and cleanup.
It projects budgets into remote Kueue v1beta2 ResourceFlavor/ClusterQueue/LocalQueue
and ResourceQuota through `cozyai-controller` SSA. Namespace hard ceilings include
on-demand and queued workloads; removed resource limits become zero. Independently
budgeted classes must advertise distinct extended resources.

Bootstrap registers per-cluster meter credentials as Secrets in `cozy-ai`, labelled
`ai.aenix.io/meter-credential=true`, with `cluster`, `tenant`, and lowercase-hex
`tokenHMAC` (HMAC-SHA256, meter `hmacKey`). Plaintext remains in workload Secret
`cozy-ai-system/cozyai-meter-agent`, key `token`. Agent ingest uses the public
HTTPS `/internal/meter/v1/intervals` route. This is the PR #4 authentication contract.

`internal/gitops.CheckWrite` and `WriteConflict` implement the public 409 rule.
An optional controller TLS admission webhook guards ai.aenix.io UPDATE/DELETE
using the stored object and an exact allowlist of trusted reconciler identities.
`cmd/cozyai export` exports Kubernetes-backed ai.aenix.io objects; gateway-owned
API-only key rows continue to use the gateway manifest endpoint.

### Versioned workload enrollment: bootstrap.ai.aenix.io/v1alpha1

This is the **same GPU budget source in GPU-cloud and enterprise**, not a second
enterprise quota API. A provider or the AEP Organization operator writes a
ConfigMap in the platform namespace (`cozy-ai` by default), with:

| ConfigMap field | Contract |
|---|---|
| `metadata.name` | Tenant management namespace; for AEP, `tenant-<org>-<tier>` |
| `metadata.labels[ai.aenix.io/bootstrap]` | String `"true"` |
| `metadata.annotations[ai.aenix.io/managed-by]` | `gitops` when written by GitOps or AEP; platform Helm sets it |
| `data[config.json]` | One JSON object conforming to [bootstrap-enrollment.schema.json](bootstrap-enrollment.schema.json) |

The JSON schema validates the **parsed contents** of `config.json`, not its JSON
string encoding or the surrounding Kubernetes ConfigMap. Both AEP and the
bootstrap controller use this published schema; the controller embeds the same
file. Unknown versions, fields and services are rejected. A schema version change
requires an explicit migration; v1alpha1 does not silently interpret future
versions. Pre-versioned experimental enrollments must add the `apiVersion` below.

| Payload field | Required/default | Validation / meaning |
|---|---|---|
| `apiVersion` | Required: `bootstrap.ai.aenix.io/v1alpha1` | Contract discriminator; independent of the outer ConfigMap's `v1` |
| `budgets` | Required array, up to 16 entries | `[]` explicitly allocates no GPU; absent/null is rejected |
| `budgets[].class` | Required | Unique GPUClass DNS label, at most 63 characters |
| `budgets[].nominal` | Required integer | Nonnegative signed-int64 allocation in the ClusterQueue |
| `budgets[].hard` | Required integer | `nominal <= hard`; ResourceQuota ceiling; borrowing limit is `hard - nominal` |
| `budgets[].nodeLabels` | Optional map | Valid Kubernetes node-selector labels for the flavor |
| `tenant` | Defaults to ConfigMap name | If supplied, must equal that name; no cross-tenant delegation |
| `cohort` | Optional DNS subdomain | Required when any `hard > nominal`; cohorts only share within one workload cluster |
| `meterURL` | Inherits platform defaults | Public `https://<host>/internal/meter/v1/intervals`, no userinfo/query/fragment |
| `meterCredentialsSecret` | Inherits platform defaults | Provider Secret name in the platform namespace; key `hmacKey` |
| `charts` | Inherits platform defaults | Optional overrides keyed only by `kueue`, `agent-sandbox`, `meter-agent`, `spegel` |
| `charts.<service>.url` | Inherits | HTTPS Git URL, including an air-gap mirror |
| `charts.<service>.revision` | Inherits | Exactly 40 lowercase hexadecimal digits: **commit**, not an annotated-tag object |
| `charts.<service>.path` | Inherits | Nonempty relative chart directory, no `..` |
| `charts.<service>.version` | Inherits | Nonempty chart version, distinct from image/release version |
| `charts.<service>.values` | Optional object | Recursive Helm values overrides; reserved isolation/auth settings are forced by the renderer |

The platform Helm chart publishes `cozyai-bootstrap-defaults` with
`data.defaults.json` from `bootstrap.defaults`. It contains the same `apiVersion`
and only `charts`, `meterURL`, `meterCredentialsSecret`; it cannot supply budgets,
tenant identity or cohort. Defaults are provider-owned and marked `managed-by:
gitops`. The default meter URL derives from `meter.ingress.host`; the credentials
Secret defaults to `meter.credentialsSecret`. The controller reads these defaults
for **all** enrollments, including objects written directly by AEP outside Helm.
Changing defaults requeues enrolled tenants; regular reconciliation also retries.
Explicit enrollment values recursively override defaults; maps merge, arrays
replace, explicit null/empty values are validated rather than treated as omitted.
Overrides never mutate another tenant's settings. If defaults are missing, only
an otherwise complete enrollment can reconcile; there is no unpinned fallback.

Default chart sources are pinned in platform values: Kueue v0.21.0, agent-sandbox
v1.0.12 / chart 0.1.5, the published meter-agent chart 0.1.0 from this repository,
and Spegel v0.8.2. The agent-sandbox chart includes **core**
`agents.x-k8s.io/Sandbox` and **extensions**
`extensions.agents.x-k8s.io/{SandboxTemplate,SandboxWarmPool,SandboxClaim}` CRDs;
`controller.extensions=true` enables their controllers/RBAC. Global defaults and
per-enrollment overrides support mirror URLs, commits, chart paths and images;
bootstrap always preserves extensions, leader election, namespace isolation and
meter identity settings. Providers need only budgets under
`bootstrap.tenants.<tenant>`, since Helm supplies the version and tenant identity.

**AEP mapping (ENTERPRISE.md §2).** For each `Organization.spec.ai.tiers.<tier>`,
AEP writes one enrollment named `tenant-<org>-<tier>` in `cozy-ai`, with
`apiVersion` and one budget per `gpu` map entry (`class` = key, `nominal` = `hard`
= count). It uses the GitOps marker and updates the same object on budget changes.
AEP first verifies that the sum fits that tier's share of `Organization.quotas.gpu`
and reports tier, class, requested and available counts on failure. It must not
write a competing remote ClusterQueue or ResourceQuota. Bootstrap resolves
`kubernetes-apps-admin-kubeconfig` in that tier namespace and projects the same
budgets as in GPU-cloud. AEP's `AIReady` waits for `ai.aenix.io/bootstrap-state:
Ready` **and** a matching `ai.aenix.io/bootstrap-observed-config` before enabling
workloads. The observed value is lowercase hexadecimal SHA-256 of the exact UTF-8
`config.json` bytes, one NUL byte, then the exact UTF-8 `defaults.json` bytes (empty
if the defaults ConfigMap is absent). The controller sets it only after successful
reconciliation. AEP reads both objects and compares this hash; a lingering Ready
annotation after a budget/defaults edit cannot acknowledge the new configuration.
Token budgets remain a separate `UsagePolicy`.
See [aep-tier.yaml](../examples/bootstrap/aep-tier.yaml) for the minimal object.

**Semantic checks beyond JSON Schema.** AEP must additionally check unique class
names, `hard >= nominal`, borrowing/cohort consistency, identity equality with the
ConfigMap name, Kubernetes label validity and its Organization aggregate quota.
The bootstrap controller repeats the applicable checks before remote writes,
then checks that GPUClasses exist and that independently budgeted classes do not
alias one extended resource. Cross-field numerical comparisons and catalog
lookups are not expressible in the portable JSON schema used here.

Validation failures are typed `bootstrap.ValidationError` with stable `Code`,
`Field`, `Message`. They appear as `Pending: <code>: <field>: <message>` in the
controller-owned state annotation and in `BootstrapPending` Events:

| Code | Meaning |
|---|---|
| `invalid_json` | Malformed/multiple JSON values or invalid typed decoding |
| `unsupported_version` | Missing or unsupported enrollment `apiVersion` |
| `invalid_config` | Published JSON-schema violation (unknown fields, types, bounds, source syntax) |
| `invalid_defaults` | Malformed/unsupported platform defaults or forbidden default identity/budget fields |
| `invalid_tenant` | Tenant/name mismatch or invalid/reserved name |
| `invalid_budget` | Missing/non-array budgets, invalid class/labels or `hard < nominal` |
| `duplicate_class` | A class occurs more than once |
| `missing_cohort` | Borrowing requested without a cohort |
| `invalid_cohort` | Invalid cohort DNS name |
| `invalid_meter_url` / `invalid_meter_secret` | Missing/invalid effective meter connection settings |
| `invalid_source` | Missing/incomplete effective pinned chart source |
| `invalid_kueue_config` | Invalid Kueue manager YAML string |

Validation does not rewrite an invalid provider object or partially apply it.
Missing Secrets, unresolved workload clusters, unavailable GPUClasses and Flux
readiness errors remain reconciliation failures with explanatory state/Events.
The controller owns only bootstrap state/finalizer on enrollment; GitOps/AEP owns
its data. Public write paths must respect its GitOps marker. The generic admission
webhook's ai.aenix.io resource rules do not cover core ConfigMaps, so provider
namespace RBAC also protects enrollment/defaults from tenant writes.

## AEP organization policy and inventory contract

See [organization policy](orgpolicy.md) ([Russian](orgpolicy.ru.md)) for the complete
field, role, error and dedicated Helm contract. The exact object is namespaced
`ai.aenix.io/v1alpha1`, kind `AIOrganizationPolicy`, plural `aiorganizationpolicies`,
name **default**, namespace **tenant-{org}-{tier}**. AEP owns spec and sets annotation
`ai.aenix.io/managed-by: gitops`; only the gateway owns status.

Required fields: `allowedModels` (`names[]` catalog names, `selectors[]` Kubernetes
label selectors), `modelRequirements` (`requireApproved`, `requireSigned`,
`maxRiskClass: minimal|limited|high`), `contentLogging: off|hashed|encrypted-full`.
Optional: `externalProviders[]` (`name`, `maxDataClassification:
public|internal|confidential|restricted`), `guardrails` (`policy`: tenant-local
AIGuardrails name, `failMode: closed|open`), `dedicatedGateway` (boolean, default
false). Non-off content logging requires guardrails for AISystem attribution.
An empty allowedModels selection or externalProviders list denies that category.

AIReady must require `status.observedGeneration == metadata.generation`, plus
`Enforced.status == "True"` and `Enforced.observedGeneration == metadata.generation`.
The gateway acknowledges only a loaded generation; a named guardrail service must
also echo that policy UID/generation. Unknown/missing/deleting policy or dependency
never receives a successful acknowledgement. These semantics replace the inert
AEP desired-gateway ConfigMap; AEP must create this object and consume its status.
No cozyai component consumes that older ConfigMap automatically.

Read-only public routes are `/v1/organizations/{org}/ai/models`, `endpoints`, `keys`,
`systems`, `evaluations`, `usage`, with `?tier=prod|nonprod` (default nonprod).
Authorization uses the user's OIDC token and exact organization AEP roles;
API keys and neighboring organization memberships do not authorize inventory.
The JSON envelope is `{object: "list", organization, tier, data}`. Key projections
never include material/HMAC/Secret references. Writes return 405; no policy editing
API exists. The SQL usage adapter filters by the exact tier namespace.


## Training and GPU sharing extension (K12–K14)

- `AITrainingJob` is owned by the controller, wired through `training.Setup`.
  Its immutable task executes only in the resolved workload cluster through
  Kubeflow Trainer v2/JobSet and Kueue. `spec.suspended` belongs to the user;
  meter owns `ai.aenix.io/usage-suspended`, including this new workload kind.
- Training pods use existing product `gpu-pod`, template ID `llama-factory`,
  template version `1`, GPU class and `interruptible` capacity. This is an
  allocation interval, not a new token product; no database enum migration.
- TrainJob creation is the narrow SSA exception: the controller sets initial
  `spec.suspend=true` once, then Kueue exclusively owns that field. Forcing SSA on
  it would either bypass admission or evict admitted jobs. Runtime/network policy
  use the ordinary controller field manager. Task edits require a new parent.
- Checkpoints are runtime artifacts in S3 under `<tenant>/<AITrainingJob UID>`,
  retained after deletion. ConfigMap and Secret references resolve only inside the
  tenant workload namespace. There is no cross-cluster Secret projection.
- `nim` retains the `inference-endpoint` product and normal gateway approvals,
  routing, relay authentication and token accounting. GPU allocation labels are
  identical to other inference backends.
- GPUClass gains container modes `mig` and `time-slicing`; this intentionally
  extends the upstream shim for K14. MIG resource names match the profile;
  time-slicing uses renamed `nvidia.com/gpu.shared` units and declares replicas.
  Meter-agent counts these allocated units separately by GPUClass; NIC/RDMA
  resources are excluded. DCGM utilization does not determine billing.
### External-provider token accounting (agents)

Agent Azure/Bedrock routes reserve through the same key/tenant Valkey admission
as internal inference, with additional UsagePolicy organization/provider caps.
`RateCard.spec.externalTokens.azure/bedrock` isolates external model namespaces;
`ai.aenix.io/rate-card-series` still selects the tenant's tariff.
Token events add provider, cacheWriteInputTokens, rateCardSeries, ratedCost and
uncertain. RatedCost is a trusted immutable producer snapshot; export Pricing
remains meter-owned. An uncertain event's snapshot is a budget hold and must
never be invoiced as estimated cloud usage. AEP rows retain category AI and add
provider/model tags; uncertain rows have zero cost and hold metadata.
See [external-provider billing](external-provider-billing.md) for configuration,
normalization, recovery and the executable K16-B acceptance checks.

## 13. Model risk and telemetry

`AISystem.spec.modelRisk` is owned by the independent risk function (or its
explicitly authorized GitOps identity). `IndependentValidationReady` is written by
the inventory reconciler. AEP model-promote must require a current True condition,
matching requested digest and unexpired approval on tier 1/2 at approval and apply;
missing classification or stale generation denies. Tier 3 still requires a current
classification condition and matching digest. `internal/mrm.CheckPromotion` defines
the consumer check. No cozyai component grants or writes an AEP approval.

EvaluationSchedule `monitoring` switches from canary rollback to ongoing monitoring
of a serving revision. `MonitoringHealthy`, `lastMonitoringEvaluation` and
`cozyai_model_monitoring_alert` expose threshold breaches or missing/stale evidence.
The monitoring suite returns normalized drift, quality and failure_rate. Scheduled
monitoring never modifies production weights. Existing canary behavior is retained.

Read-only `cozyai-enterprise` reports add SR 11-7, NIST RMF/AI 600-1, NYDFS RBAC,
SOX ChangeRequest evidence and actual S3 Object Lock policy verification. SOX uses
the Kubernetes AEP API with pagination, not AEP database access. Report limitations
and period semantics are documented in `docs/mrm.md`.

Telemetry is opt-in OTLP/HTTP for metrics, logs and traces, configured from Secret
environment variables in Kubernetes. Workload senders require reachable HTTPS and
authentication. It does not replace the durable audit client or the five-year WORM
sink. HTTP spans contain fixed operation names and status only. Collector configs
and backend-specific overlays live in `config/observability`; see `docs/observability.md`.
## 11. Workbench boundaries (partial implementation)

- `AINotebooks` spec belongs to GitOps/public Kubernetes configuration. Its
  reconciler exports `Setup(mgr, core.Options)` and is registered in the controller
  setup slice. It writes only status/finalizer and its UID-owned JupyterHub
  HelmRelease in the resolved **AppCluster**. Other cluster kinds fail closed.
- `AIKnowledgeBase` declares source identities, embedding dimensions/model,
  grounding model/threshold and bounded synchronization cadence. Its reconciler projects provider-approved runtime configuration and creates an
  index initialization Job plus retrieval runtime. `RetrievalReady` is separate
  from `Ready`; source ingestion is not yet connected.
- `internal/workbench` owns reusable retrieval, ingestion and draft-registry
  functions. It does not import another component's private implementation.
  Gateway calls use its documented HTTPS OpenAI API and the user's bearer token
  plus `X-Tenant`. The gateway remains the authority for usage/guardrails.
- `cmd/workbench-api` runs in an organization app cluster, serves TLS on 8443,
  and currently exposes `POST /v1/search`, `POST /v1/answer`,
  `POST /v1/references/authorize` and `/healthz`. Identity comes
  exclusively from verified OIDC, never client-supplied tenant/group JSON.
  The workload service port is intentionally separate from management API ports.
- Qdrant ACL predicates run before vector ranking. Source grants and token group
  membership expire after 14 minutes; requests last at most 30 seconds. Failed
  sync never renews a lease. Current source authorization must also govern future
  history/trace reads; that integration is not yet shipped.
- MLflow is a draft registry and cannot issue approval. Export creates an
  immutable signed Model candidate; the catalog scanner computes the authoritative
  digest. The external AEP `model-approve` handler approves that scanned Model,
  with `model-promote` remaining a separate operation. No ModelApproval is created
  by workbench code or inferred from MLflow tags.
- No workbench configuration tables are added to the platform database. MLflow
  runtime state belongs in the organization Cozystack Postgres and artifacts in
  its bucket. Chat, tracing and content policy grants remain open integration work. RAG
  persists metadata through `internal/audit` before issuing model requests or
  releasing content; unavailable/full spools fail closed. Two StatefulSet replicas
  retain independent encrypted-class PVCs and deliver to the public HTTPS AEP
  `/cozyai` endpoint with an organization token. Delivery is at least once;
  downstream deduplication uses event IDs. See [workbench.md](workbench.md).

Workbench `/v1/answer` shares the search input and OIDC boundary. Its model names
and grounding threshold come only from Kubernetes-projected configuration.
Generation and judging use the user bearer token and X-Tenant. All retrieved
model-input chunks are reauthorized from Qdrant with all-replica consistency
between stages and before the buffered result is returned. Source content or
configuration changes invalidate the result. No history is persisted by this
endpoint. The writer-only `workbench-index` command creates missing collections
and mandatory ACL indexes; it never alters mismatched existing schemas or drops
data. This command is separate from the read-only retrieval runtime.

`POST /v1/references/authorize` checks 1–100 saved `{id,document,sha256}`
references using current all-replica ACLs and exact content digests. It repeats
the index check after durable audit persistence, returns 204/no body/no-store,
and issues no reusable grant. Consumers must supply the complete trusted stored
provenance and separately enforce record ownership and content-log-access;
this endpoint alone does not authorize history decryption. See
[reference authorization](workbench-reference-authorization.md).
To capture that complete set, `/v1/answer` accepts optional
`include_references: true` and adds server-computed `references` and
`knowledge_base` to the authorized response. References bind every generation
input, including uncited chunks; the model cannot choose or supply them.
The default answer response remains `{answer,citations}`.

Knowledge runtime provider configuration lives only in the controller-namespace
ConfigMap `cozyai-workbench-runtime`, keyed by `<tenant>.json`. Tenant CRs cannot
choose runtime trust/credential parameters. Reader and writer keys must be in
separate workload Secrets. Resource/collection identity includes the CR UID;
foreign objects are not adopted. The finalizer removes owned runtime objects,
retaining namespace, Secrets, volumes and index data. Root Ready requires current retrieval replicas and both ingestion replicas ready
with completed current-revision inventories and no pending/failed source work. Embedding model/dimensions are immutable.

Workbench answer errors distinguish content decisions from availability:
`422 {"error":{"code":"answer_not_grounded"}}` means the judge result was
below threshold or invalid. A transport/upstream failure returns
`502 {"error":{"code":"grounding_unavailable"}}`. Neither returns partial
answer content. Judge completions must finish with `stop`, without refusal or
tool calls, and contain unique, authorized citation IDs.

### Untrusted parser handoff

`internal/workbench/parser` owns per-attempt AppCluster sandbox resources;
`images/workbench-parser` reads `/input/source.<pdf|docx|html|md>` and atomically
creates `/output/result.json`. Result schema 1 contains only `attempt`,
`input_sha256` and `text`, in addition to `schema`. Unknown fields are rejected.
No source permissions, service keys or user tokens cross into the parser.
`Runner.Result` requires successful Job completion and fresh trusted source ACLs;
`ReadResult` binds attempt/digest and preserves the ACL check time. Parsing does
not authorize embedding/index writes. The source connector must revalidate current
source version/permissions before passing the document to `rag.Ingest`. The queue
and source-adapter orchestration of this boundary remain unfinished.

Provider `KnowledgeRuntime.ingestion` entries bind source credentials/group
mappings to a knowledge name and UID. A nonempty array requires an exact binding
for every reconciled knowledge CR. Source name/kind/URI/Secret must match the
provider entry; unknown or substituted identities fail closed. The controller
prepares a content-addressed immutable migration configuration and AppCluster Job
with only database DSN/trust credentials, no Kubernetes token. Only JobComplete
permits subsequent serving; JobFailed wins over conflicting completion. This
schema-preparation gate does not assert ingestion readiness or deploy workers.

Parser reservations use two fixed coordination.k8s.io/v1 Lease names per knowledge
UID. The worker creates metadata-only requests; KnowledgeReconciler provisions and
cleans their AppCluster namespaces. Lease UID and namespace UID are independently
checked. Controller-owned finalizers protect cleanup, with a ten-minute expiry
based on API creation time. Namespaced staging rights and exact namespace/runtime
GET rights are separate grants. No worker namespace or Pod listing is necessary.
Broker mode disables the worker's namespace-listing orphan reaper. Worker deployment
is gated on successful schema migration and active request admission. Request admission is installed
by KnowledgeReconciler: exact worker/slot CREATE, controller-only UPDATE, immutable
request identity, fail-closed CEL, and 403 rejections. The controller discovers its
AppCluster principal through SelfSubjectReview, waits for checked policy generation,
and probes actual enforcement with a dry-run CREATE before processing reservations.


Broker-mode parsing uses a single controller-created `session` Pod. Its worker
Role allows GET/exec of that exact Pod and isolation reads, with no Pod/Job writes.
The reservation-template version fences old broader grants. Session lifetime is
300 seconds; the parser subprocess retains its 120-second deadline. Input, parser
execution and bounded output use private exec streams; namespace/Pod UID and
isolation are checked before every phase. The direct Job runner remains trusted
provider-admin tooling, not the broker worker's authority.


KnowledgeReconciler deploys two S3 ingestion worker replicas with retained per-Pod
1-GiB audit spools, explicit credential projections, request-only base RBAC and
private loopback health probes. Provider configuration/Secret-reference changes
revoke request authority and drain old Pods before replacement. Withdrawal revokes
request authority before worker/parser cleanup and retains customer PVCs/Secrets.
`IngestionRuntimeReady` reflects current worker progress only; overall `Ready`
remains false pending durable source-synchronization verification.

Notebook credentials: the managed Hub exposes a POST-only, own-user scoped gateway
access-token endpoint. It refreshes IdP state and rechecks subject/allowed groups;
refresh tokens and full auth_state never leave Hub. No gateway token is put into
Pod environment. The mounted synchronous notebook helper fetches credentials per
request, fixes X-Tenant and gateway origin, rejects redirects and disables automatic
inference retries. Existing servers require one restart to receive the new scope
and helper. Scope is `custom:cozyai:gateway-token!user`, not `admin:auth_state`.

Workbench `upload` knowledge sources use the same provider-bound S3 location,
versioned discovery and authoritative effective group-read probes as `s3` sources.
The file uploader authenticates directly as the uploading user's source identity;
it never receives ingestion reader/group credentials or assigns chunk ACLs. Its
receipt identifies only a versioned SSE-KMS object, not completed indexing. Failed
writes have unknown outcome and are not automatically replayed or deleted. Source
bucket policy and audit must enforce the provider-approved landing prefix and key;
client configuration is not an authorization boundary.

Workbench Confluence Cloud v2 sources bind one exact HTTPS origin and positive
numeric `spaceID` to `https://<origin>/wiki/api/v2/spaces/<spaceID>` in the declared
source URI. Provider credentials map distinct effective source identities to the
approved Keycloak groups. Actual view probes determine inherited access; no
client-supplied ACL or cached grant bypasses the probes. Only current pages and
raw storage HTML are supported. Pagination is bounded, durable and generation
fenced; expired remote cursors restart scanning without deleting committed work
or renewing ACLs. See `docs/workbench-confluence.md` for provisioning prerequisites
and limits; attachments and Data Center are outside this connector's protocol.

Workbench SharePoint sources bind a canonical library `listID` and HTTPS site
`endpoint` to the exact declared URI `<endpoint>/_api/web/lists(guid'<listID>')`.
Only delegated read-only source users may probe effective groups; app-only tokens
cannot stand in for user permissions. Actual file reads, including source download
restrictions, govern ACLs. Numeric item-ID discovery uses durable checkpoints and
never follows remote continuation/download URLs. Provider identity integration
must rotate projected delegated tokens before expiry and maintain exact effective
group-user equivalence. See `docs/workbench-sharepoint.md`.

Workbench's internal saved-answer journal (`internal/workbench/history`) accepts
writes only from trusted generation code and binds encrypted records to the row
ID, owner, tenant, AISystem UID and complete source provenance. Reads require a
current content-log-access grant, owner match, current all-replica source checks,
durable audit and final retention/key availability. Configuration stays Kubernetes-
owned. This is not an HTTP or browser-write contract and is not yet wired into
LibreChat persistence. See `docs/workbench-history.md` and its `.ru.md` counterpart.

The request-scoped history `RemoteSources` adapter forwards the current verified
user bearer over explicitly configured TLS to the provider-resolved RAG origin.
Successful reference authorization binds the knowledge base, tenant, subject SHA256
and optional request UUID nonce in `X-CozyAI-*` response headers; the history adapter
requires all bindings and `no-store`, rejects redirects/replays, and caches nothing.
See the saved-answer journal contract for exact headers, limits and runtime duties.

The knowledge service accepts a trusted `AnswerRecorder` implementation;
`history.Journal.RecordAnswer` binds its generated question/answer/citations and
all-input references to the provider-selected AI system. When configured, storage
failure blocks content release; `saved_answer_id` is only an opaque receipt, never
a grant. Browser requests cannot set provenance or identity. Production command
wiring and LibreChat routes are still separate release gates; see the journal docs.
