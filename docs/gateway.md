# Model gateway

`cmd/gateway` serves the OpenAI routes at port 8080. Port 8081 serves health,
readiness, Prometheus metrics and the pod-local drain hook. The deployment has
at least two replicas. Configuration comes from a mounted Kubernetes ConfigMap;
credentials and HMAC peppers come from mounted Secrets. No prompt or response
content is written to operational or audit logs.

## Configuration and operation

The platform chart renders `gateway.config` as JSON. The credential Secret has
`database-url` and `valkey-url` files; S3 uses `AWS_ACCESS_KEY_ID` and
`AWS_SECRET_ACCESS_KEY` from that Secret. The pepper Secret has one file per HMAC
key ID, containing at least 32 bytes, and a `current` file selecting the ID.
Rotate by mounting both peppers, changing `current`, reissuing keys and finally
removing the old pepper. Restart pods after changing the mounted configuration.

Set `providerTenant`, OIDC issuer/audience, default RPM/TPM/concurrency, optional
HTTP guardrails URL/failure policy, S3 endpoint/bucket, and the batch worker
endpoint ID. External routing is denied unless the provider has an HTTPS URL,
explicit tenant list and a region present in `regions`; models are enumerated.
An external credential is read from its configured `tokenFile`. Redirects are
not followed, and client Authorization is never forwarded to an upstream.

NetworkPolicy denies egress except DNS and the explicit
`gateway.networkPolicy.egress` rules. Supply destination selectors/CIDRs and
ports for Kubernetes API, Postgres, Valkey, model upstreams, JWKS, S3, filters
and any allow-listed external providers. No tenant-to-management pod-network
connectivity is required. Set `trustedProxyCIDRs` to ingress peers if key network
restrictions must use client addresses from X-Forwarded-For. Other peers cannot
spoof those addresses. The public ingress has `/v1`, `/admin/v1/keys`, `/v2`
and only the exact meter ingestion path described in the contracts.

Request limits default to 8 MiB for JSON inference, 32 MiB for transcription and
64 MiB for file uploads. JSON route limits can be overridden by path in
`bodyLimits`. Multipart audio is passed through; JSON tools, schemas and image
fields are preserved. A configured JSON guardrails hook rejects multipart audio
rather than bypassing the policy. Streams default to 600 seconds and shutdown
to at least the stream duration plus 15 seconds. Readiness fails immediately on
drain; HTTP shutdown waits for active streams. No HTTP server write timeout
cuts off an active SSE response before its request deadline.

## Authentication and declarative keys

API keys use `sk-cozy-<8 character prefix>_<32 random bytes in base62>`; only
HMAC-SHA-256 is stored. `POST /admin/v1/keys` accepts `name` and an APIKey `spec`
without a material source, and returns `key` exactly once. `GET` lists metadata;
`DELETE /admin/v1/keys/{id}` revokes. All require an identity authorized by SAR.
Use `X-Tenant` when identity belongs to multiple tenants.
`GET /admin/v1/keys/{id}?format=manifest` exports an APIKey without material; fill
in `secretTarget` before applying it. GitOps keys cannot be revoked through this
API (409 `managed_by_gitops`). Key TTL is bounded by `maxKeyHours` when configured.

`internal/controller/apikey` is registered in the leader-elected controller.
It creates material once in the requested Secret, then projects its HMAC and
metadata to the store. It recovers the same material if a status write fails,
rotates on missing Secret, reads External Secrets material, checks changes every
two seconds and revokes before removing its finalizer. Management targets must
stay in the tenant namespace; workload targets use `ClusterResolver` without a
management fallback. The controller needs the same pepper and database Secret.

Key caches use LISTEN/NOTIFY, two-second incremental polling and a 30-second full
sync. Unknown keys fail closed after 30 seconds without full synchronization.
Known keys remain usable during a database outage, as required by DESIGN 4.4.
The five-second revocation target requires a working notification or polling
path. A simultaneous database/notification partition cannot both preserve
cached-key availability and propagate a new revocation; DESIGN A5's stronger
partition-time assertion is impossible without an independent revocation feed.

OIDC validates signature via discovery/JWKS, issuer, expiry and audience. Groups
map to `tenant-<name>-admin|super-admin|use|view`; only use/admin roles invoke
models. The verified subject is the usage user. This is an identity exchange at
the gateway boundary; it does not issue a second bearer credential or expose a
standalone RFC 8693 token endpoint.

## Routing, activation and limits

Tenant-owned published names win over public provider names. Explicit
`<tenant>/<endpoint>` names retain visibility checks. LoRA aliases select the
adapter's upstream model name. Revision weights are sampled per request;
zero-weight mirror revisions receive copies whose responses are discarded.
Multi-revision status must supply individual URLs. Endpoint failure reasons map
to the stable contract errors.

Cold requests create the deterministic activation Lease and wait in a bounded
per-endpoint queue (100 requests per replica, 120 seconds). Lease ownership is
renewed every ten seconds, expired leases can be taken over with optimistic
updates, and readiness is read through the Kubernetes watch cache. Only the
controller scales workloads. New traffic stops when the shared draining marker
is present; existing traffic updates the shared inflight and last-request keys.

Valkey atomically checks RPM, reserved TPM, concurrency and budget for each
entity. Cross-entity failure compensates prior reservations. Output is reserved
using the requested maximum, or an injected default of 4096. Input reservation
uses request bytes as a conservative text-token bound; fallback usage estimates
use bytes/4. Actual upstream counts settle the reservation, including cached
input pricing. Money uses decimal/rational Go arithmetic and integer nanounits;
values above the exact Lua integer safety range are rejected.

During Valkey failure non-budget limits fall back to floor(limit/replicas).
Replica-local counters include successful shared admissions; after an outage a
replica stays in local mode for the rest of that minute to avoid getting a fresh
allowance on recovery. Budgeted calls fail closed when shared budget state is
unavailable. This is intentionally stricter than the general local-limit
fallback. Configure replica count to include the maximum concurrent replicas,
including rollout surge, when relying on fallback bounds.

With healthy Valkey admission itself has zero counter overshoot. To bound
settlement overspend, a budget entity permits at most one unsettled request per
replica, even if the key concurrency cap is higher. Tokenizers, remote multimodal
inputs and upstream noncompliance can make an actual request cost exceed its
reservation; the additional exposure is bounded by those in-flight requests
(one per replica), plus events still in journals after loss of shared state.
Budgeted calls fail closed while Valkey is unavailable. Rate fallback is an
availability tradeoff: a partial network partition with some replicas still
using shared counters cannot guarantee the same bound as a healthy shared
limiter. Whole-service fallback applies floor(limit/replicas).

Budget state seeds from usage history and UsagePolicy status. Calls are refused
if their price or durable seed cannot be read. The UsagePolicy annotation `ai.aenix.io/rate-card-series` selects the series
(default otherwise). Both gateway and meter use `internal/rating` Book.At,
TokenCost and Nano with exact big.Rat arithmetic and identical final rounding; key budget history is priced with the immutable card effective at each
request start, including cached input and batch discounts. Missing historical
prices fail closed. Tenant budget state comes from the meter-owned UsagePolicy
status. Persist journals and run meter evaluation to bound unflushed exposure.

## Usage, audit and guardrails

SSE is read one bounded event at a time and downstream writes apply backpressure.
Chat/completion streaming requests force `include_usage`; injected usage-only
chunks are removed unless requested by the client. Responses usage is read from
its native response envelope. Missing usage or an interrupted stream produces
`estimated=true`, with output counted from deltas. Successful upstream requests
carry tenant, key, user, organization, tier, project, component, AI-system, model
and revision. Upstream HTTP failures are not charged.

Each event is appended and fsynced before being handed to batched idempotent
Postgres insertion. Checkpoint updates use fsync/rename/directory fsync. A torn
last append is truncated on restart; corrupt complete records stop replay.
Acknowledged segments may be compacted; replay duplicates are harmless. An
accounting append failure takes the replica out of readiness and stops new
requests. An in-flight request can already have been delivered when its final
append fails; monitor disk capacity and preserve the journal.

`emptyDir` survives container restarts, not pod deletion. Set
`gateway.spool.existingClaim` to an RWX PVC for persistent per-pod directories.
Old pod directories are discovered and replayed at startup and every 30 seconds;
exclusive file locks skip journals still owned by live replicas. Do not mount the
same journal file into two processes. Postgres outages retain events locally. This
implementation does not mirror each event simultaneously to emptyDir and a
second PVC.

Audit JSON lines follow `aep.audit/v1` field order and SHA-256 chaining from AEP
`internal/audit/event.go`. Each boot uses a unique stream; collectors must retain
external checkpoints and deliver to WORM/SIEM storage. The gateway itself does
not provision those sinks. Content logging is off; encrypted-full content logs
and access approval workflows belong to the later AI-system logging service.

The optional guardrails service accepts `{phase,tenant,model,body}` and returns
`{action:"allow"}`, `{action:"mask",body:...}` or `{action:"block"}`. The default
timeout is two seconds. Policies choose fail-open or fail-closed. Post-stream
checks run on each JSON SSE event before release, so a block can terminate a
stream but cannot retract earlier events.

## Files and batches

Files are tenant-scoped, stored in configured S3 (or inline in Postgres without
S3), with SHA-256 and metadata in the database. JSONL batches require unique
`custom_id`, POST, matching route, visible/allowed model and no streaming.
A batch UUID identifies the serverless job; a leader-elected loop retries handoff.
The configured serverless worker executes customer input in its workload
cluster. No worker runs in the gateway pod.

The envelope includes `kind`, `batch_id`, `tenant`, `input_file_id`, `endpoint`
and key attribution. `input` contains either `jsonl` (at most 512 KiB) or an
object-store `ref`, and its `sha256`. A compatible worker must read that input,
revalidate authorization/policy at execution time, account discounted token
usage, and return `{output: "<JSONL>", errors: "<JSONL>"}`. Gateway publishes
result files and terminal status, and forwards cancellation to the queue.
The gateway supplies the queue interface and PostgreSQL producer adapter; a
batch-execution worker is not supplied by this component. End-to-end batch
execution therefore requires deployment of that serverless worker.

## Verification

Run `GOFLAGS=-p=2 nice -n 10 go test ./...`, `go vet ./...` with the same flags,
and `make charts-lint`. Set `COZYAI_TEST_PG_DSN` for real Postgres tests; CI runs
those against Postgres 17. Tests use httptest upstreams/JWKS/guardrails, miniredis,
fake Kubernetes clients and store fakes. Concurrency checks cover 200 requests
across three replicas and 50 concurrent cold requests creating one Lease.
No Docker, model downloads or workload-cluster changes are needed locally.
