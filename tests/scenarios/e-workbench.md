# Workbench acceptance criteria

These are release gates, not claims that they have passed. Missing fixtures,
credentials or integrations are **blocked**, never successful skips. Executable drivers cover E5 retrieval and the separate K17 grounding corpus
gate. Other rows remain acceptance work; no live pass is implied.

| Scenario | Fixture and action | Numeric gate | Evidence |
|---|---|---|---|
| E5 retrieval | Two users with disjoint source groups, 100 protected documents; search before and after source ACL removal | Zero unauthorized chunks/scores; source revocation ≤900 s; retain an independent accessible baseline throughout | `tests/e2e/workbench.py`, token-free JSON measurements |
| E5 outage | Stop ACL connector for 20 min and continue retrieval | Expired grants return zero chunks after 840 s; request deadline ≤30 s | `TestRevocationDeadlineDuringConnectorOutage`; live outage still required |
| E5 history/traces | Revoke source after an answer and a trace have been saved; read through all UI/API/export paths | Zero revoked text/citations in 900 s, including cached history and traces | Blocked until history/trace integrations exist |
| E6 | Keycloak login; spawn each GPUClass profile; call gateway from two users 100 times each; stop activity | 100% pods in AppCluster; exact configured GPU resources; 200 calls attributed to correct subjects; idle pod removed within idle timeout +120 s | Controller tests and upstream chart rendering; live SSO/kernel/meter assertions still required |
| J4 notebook/MLflow | Record run and immutable version, export signed weights, scan Model, submit model-approve, distinct human approval | Zero deployment authority from MLflow tags; exact scanner digest; zero self-approvals; no executable pickle imports | Registry tests; live AEP approval still required |
| J5 | Application's own key uses gateway and configured guardrails | 100 requests attributed to application component; forbidden model gets 403; revoked key denied ≤5 s | Existing gateway coverage; workbench stand composition still required |

Run unit tests with `GOFLAGS=-p=2 nice -n 10 go test ./internal/workbench/... ./internal/controller/workbench`.
For chart compatibility set `COZYAI_JUPYTER_CHART` to the mirrored JupyterHub
4.3.1 archive. CI downloads only the chart, never model weights.

Live retrieval driver: `python3 tests/e2e/workbench.py --config /secure/fixture.json`.
The JSON requires `fixture` (prefix `workbench-e2e-`), `search_url`, `query`,
`revoked_document`, `baseline_document`, `allowed_token_file`,
`denied_token_file`, `source_revocation_url`, `source_admin_token_file`.
The source adapter must revoke at the real source and acknowledge only after
commit; deleting Qdrant points directly invalidates the experiment. Token files
must be renewed by the fixture's OIDC client, without changing the user's groups.
Use separate organizations and operator-owned fixture documents. No default
stand credentials or destructive source URLs are supplied.

### E5 audit delivery and release boundary

- Disconnect the audit receiver for 180 seconds; successful searches must have
  durable `.requested`, one `.source` per chunk and `.release` records on their
  serving replica PVC. Content fields and bearer tokens: **0** occurrences.
- Restart each replica in turn while disconnected; reconnect the receiver and
  require **100%** of recorded event IDs delivered within **120 seconds**, with
  **0** missing unique IDs after receiver deduplication. At-least-once duplicates
  are permitted, changed payloads for the same ID are not.
- Fill the 64-MiB spool or deny writes; **100/100** requests must return 503 with
  **0** content bytes and **0** model requests when the initial append fails.
  Fail a source/release append after inference: **0** answers may be returned.
- Change authorization/configuration while an append is delayed: **0** expired
  or withdrawn results may be released. Resume only after a durable writer works.

Automated boundary/restart tests: `go test ./internal/workbench/service
./internal/controller/workbench ./cmd/workbench-api`. These use HTTP/fake clients;
the actual 180-second outage, PVC restart and SIEM/WORM checks remain stand gates.

### E5 durable scheduling boundary

`TestPostgresDurableQueue` in CI's Postgres job: **10** competing claimers obtain
at most **1** live lease per document; foreign-tenant and superseded acknowledgements
accepted: **0**; lease ceiling **300 seconds** measured by database time; retry
backoff at most **300 seconds** and **8** attempts before retaining failed state.
Restart must preserve the pending source revision and issue a different attempt
UUID. These queue tests do not replace source/pipeline revocation acceptance.

Durable inventory gate: at most 1,000 references per transaction and a 60-second
page deadline; a failed page persists zero partial queue rows and does not advance
the cursor. Two commits for the same checkpoint produce exactly one accepted
commit. A configuration change rejects all old-generation pages. Completed scans
wait 30–600 seconds using database time. Inventory completion alone never deletes
unseen documents or marks ingestion Ready. CI exercises transaction rollback,
restart, stale pages and knowledge/tenant confinement against real Postgres.

### Ingestion schema preparation (E5)

`go test ./internal/controller/workbench ./cmd/workbench-ingest` covers the
provider binding and migration gate. Require zero accepted source/Secret/UID
substitutions, zero source/gateway/index/audit credentials in the migration Pod,
zero Kubernetes service-account tokens, no serving creation before index and
migration JobComplete, and rejection when JobFailed and JobComplete coexist.
Migration bounds: Job deadline <=300 seconds, backoff limit 3, transaction <=60
seconds. These are executable local contract checks; live Postgres/schema and
AppCluster policy validation remain separate acceptance runs.

Ingestion runtime health gate: readiness is false until every loop succeeds and
on any task failure or configuration rotation. Retryable dependency failure keeps
liveness true. No liveness at a supervisor age >=10 seconds, a running-task age
>=420 seconds, or idle age >=task interval+10 seconds; task contexts are bounded
by 360 seconds. Probe responses expose zero source/configuration/content bytes.
Unit tests use controlled timestamps; deployment and live synchronization SLO
acceptance remain separate.

Worker deployment gate: zero worker StatefulSets before JobComplete migration and
active request admission; exactly two desired replicas afterwards. Each replica
has a separate retained 1-GiB spool. A changed config/Secret reference removes
request authority and scales the old revision to zero before replacement; zero
new workers while old Pods remain. Withdrawal removes owned workers while
preserving Secrets/PVCs and foreign objects. `IngestionRuntimeReady` requires
current-generation updated/ready replica counts of two; this is not overall
source synchronization readiness. Envtest validates restricted Pod admission.

Durable ingestion readiness: query period 1 s, database deadline 5 s. All configured
sources must have completed, unexpired inventories at the exact active revision;
zero pending/in-flight/failed rows is required. Missing sources, changed revision,
foreign tenant/knowledge UID and expired inventories must produce false. Exercise
`TestPostgresDurableQueue/synchronization` against the isolated CI Postgres schema.

Controller readiness must remain false after migration and retrieval alone. With
2 current ready retrieval replicas and 2 current synchronized ingestion replicas,
Ready becomes true. Reducing ingestion ready replicas to 1 must clear Ready on
that reconciliation, without reusing the previous True condition. Covered by
`TestIngestionReconciliationOrderAndWithdrawal`; this does not replace live probes.

J4 MLflow evidence driver: `workbench-e2e mlflow` uses zero writes, a 30-second
whole-check deadline and 15-second registry/API requests. Draft phase requires
zero matching approvals; approved phase exactly one current matching approval and
an applied AEP receipt from a distinct human. See
[stand procedure](../../docs/workbench-mlflow-acceptance.md). Fake-client negative
checks are `TestMLflowEvidenceRejectsUnsafeAndStaleApprovals` and
`TestMLflowDraftHasNoApprovalAuthority`; actual two-phase stand run is separate.

E6 notebook renewal: `tests/notebook/test_gateway.py` runs against JupyterHub 5.4.1,
OAuthenticator 17.3.0 and OpenAI 2.3.0. Ten concurrent refreshes for one user must
have maximum concurrency 1. Token responses contain zero refresh tokens/auth_state;
foreign-user scope and withdrawn groups are denied. Expired access causes the real
OAuthenticator refresh path (old userinfo rejection, refresh grant, new userinfo).
A 401 gateway response produces exactly one inference request, with the renewed
user access token and configured X-Tenant even if caller headers conflict. Hub
refresh deadline 10 s, auth-state read 5 s, client credential socket timeout 30 s.
Mocked IdP/API tests do not replace a live notebook/Keycloak/per-user-metering run.

Run `tests/e2e/workbench_notebook.py` inside each of two disposable notebook
servers. Each must complete 100 distinct gateway requests across initial token
expiry in less than 900 seconds, preserving subject and tenant and reporting
positive usage. `workbench_notebook_meter.py` must match all **200** request IDs
and exact token totals to **two distinct subjects** in the actual meter export:
**0** missing, duplicated or misattributed records. Diagnostic `--calls 2` cannot pass this gate;
the driver does not infer persisted metering from a gateway usage response.

E5 upload source: `TestUploadEncryptedVersionedLanding` requires zero PUTs when
versioning is suspended; at most one PUT on denial, retry or redirect; and rejects
missing SSE-KMS confirmation or version ID. Empty and >16 MiB payloads never reach
the network. `TestUploadRequiresMatchingProviderBinding` forbids changing a source
kind without current provider authorization. The uploader sends zero ACL/tag/group
headers; downstream S3 permission-probe tests remain mandatory. Live 900-second
revocation procedure is in the file-upload section of the workbench guide.

J4/S3 MLflow recovery: `tests/e2e/workbench_mlflow_recovery.py` compares one frozen
tracking run, one numeric registry version and the exact public artifact across
two distinct HTTPS origins. Six reads, zero writes, total deadline <60 s; any
metadata/artifact difference fails. Required independent backup provenance and
RPO/RTO evidence are never inferred. See [procedure](../../docs/workbench-mlflow-recovery.md).

J4 migration safety: the rendered chart must contain the exact tested migration
script. Lock and child upgrade limits are 180 s each; outer deadline 380 s,
connect timeout 10 s, lock statement timeout 10 s. Child failure/timeout and SQL
exceptions produce one fixed error with zero URI/password bytes. Tests prove the
advisory session remains open during upgrade and no upgrade starts after lock
exhaustion. Actual N-1 schema/rollback acceptance remains a separate live drill.

### E5 Confluence source boundary

Confluence Cloud v2 source fixtures must prove **0** cross-space references,
**0** unauthorized body fetches, **0** grants renewed on 401/transport failure,
and **0** stale-generation commits after cursor expiry. Discovery permits at most
**250** references per response, **10,000** responses per scan, **16 MiB** per
response and **60 seconds** per operation. Real Postgres restart tests preserve
**100%** of already queued documents. Run the E5 retrieval driver above against a
real source-group restriction change and require revocation within **900 seconds**;
no direct index deletion. Fixture provisioning: [Confluence runbook](../../docs/workbench-confluence.md).

### E5 SharePoint source boundary

Require **0** grants for metadata-only users whose actual file download is denied;
**0** app-only or expired-token probes; **0** redirect/foreign-origin downloads;
**0** grants renewed on partial probe failure. Discovery is bounded to **250**
items/response; response bodies **16 MiB**, requests **15 seconds**, operations
**60 seconds**. Reader metadata must retain the exact file ETag through probes
and fetch. Execute the E5 retrieval driver against actual source revocation with
a **900-second** ceiling; [fixture setup](../../docs/workbench-sharepoint.md).

### J5 document-store prerequisite

Run `tests/e2e/documentdb/probe.mjs` against an isolated candidate backend with the
pinned LibreChat message schema and Mongoose 8.24.9. Within **120 seconds**: both
collections accept all declared indexes; **2/2** cross-collection commit checks,
**3/3** explicit/duplicate abort checks, **0** partial writes and **0** foreign-owner
rows in the owner-filtered query. Sorted pagination, atomic increment, bulk update
and aggregation must agree with the public fixture; cleanup must delete both
newly created collections. TLS hostname/CA checks are mandatory. See
[procedure](../../docs/workbench-documentdb-contract.md). This is a storage protocol
prerequisite, not proof of application authorization, history encryption, TTL
execution or E5 revocation. Those gates remain independent.

Transaction visibility additionally requires an independent authenticated client:
**1** visible committed baseline, **0** visible uncommitted rows, **1** row visible
after commit and **0** rows visible before abort. These three visibility assertions
do not claim repeatable-read semantics or complete concurrent-write isolation.

### J5 DocumentDB hosted-gateway startup prerequisite

The prepared source gates `pg_documentdb_gw_host` startup on PostgreSQL
`RecoveryFinished`. In a disposable PostgreSQL 17 primary/physical-standby fixture:
prove TLS/SCRAM write and rollback on primary; require **10 consecutive**
connection-refused observations at the standby Mongo-wire port (**1 s** apart),
then fence/stop the primary and promote the standby. Require **100%** preservation
of committed fixture records, **0** aborted records and a successful new committed
transaction. Run the pinned `tests/e2e/documentdb/probe.mjs` contract against the
promoted hosted gateway with its **120 s** deadline. This is a startup/promotion
prerequisite, not split-brain, operator HA or full LibreChat acceptance.

Driver: `timeout 240 sh tests/e2e/documentdb/host_fixture.sh`; [fixture inputs](../../docs/workbench-documentdb-source.md).

The image qualification job runs the same J5 prerequisite against
`Dockerfile.workbench-documentdb`'s `qualification` target with no external
network, **2 CPUs**, **3 GiB** memory and a **240 s** whole-fixture deadline.
The independently enforced Mongoose deadline remains **120 s**. Require zero
missing runtime shared libraries and successful cleanup; no upstream schema
fetch is permitted during execution. See [image qualification](../../docs/workbench-documentdb-image.md).

E6 placement/idle observer: `workbench_notebook_idle.py` requires the approved
GPUClass resource count and digest, actual matching Ready node, two consecutive
Pod-absent observations **1 s** apart within **idle timeout +120 s**, and unchanged
Bound home PVC UID. **0** API mutations. Failure/eviction, node outage, replacement
and storage loss cannot pass. Start before activity stops and attach Hub/culler
and deletion audit; [observer protocol](../../docs/workbench-notebook-idle.md).

### E5 saved source reference authorization

`POST /v1/references/authorize` accepts 1–100 references, with a 30-second deadline
and ACL age strictly below 14 minutes. All-replica reads must validate every source,
including uncited generation inputs; repeat after audit persistence. Success is
204/no body/no-store. Revocation, changed evidence, stale ACL, missing points,
index failure or audit failure releases zero source content. TLS regression tests:
`TestSavedReferencesRequireCurrentACLAndIdenticalEvidence`,
`TestSavedReferenceBoundsBeforeNetwork`, `TestReferenceAuthorizationBoundary`.
Full history-reader integration/live AppCluster acceptance remains NOT RUN.

### E6 / J5 LibreChat identity preparation and SSO start

Run the EN/RU [identity profile procedure](../../docs/workbench-librechat-identity.md).
The renderer accepts <=32 KiB, 1–64 distinct models and zero extra input keys;
unsafe destinations, shared credentials and header overrides must produce zero
stdout configuration. Pinned upstream helpers must resolve two users independently,
observe one access-token rotation, reject freshness at the 30-second buffer boundary,
and emit zero access/ID/refresh token values into captured logs. Source digest,
size or permission drift must prevent import. These are helper/configuration gates,
not proof of a complete login or HTTP request through LibreChat.

The native final header resolver must also preserve the fixed organization header,
isolate four alternating requests from two users and one subsequent token rotation,
reject expired/missing OpenID credentials with 401, and omit credentials for two
non-OpenID contexts. Repeated resolution within a request must not expand user data
into environment values. Every request uses a fresh deep copy: resolved maps must
not be reused across requests. SDK fallback and application config lifecycle remain
integration gates; this source contract does not qualify them.

On a deployed `workbench-e2e-*` fixture run `tests/e2e/workbench_chat_sso.py`.
Two fresh GETs complete within 60 seconds; both return exactly one 302 Location
at the configured Keycloak realm, authorization code flow with S256, exact
client/callback/scopes and independent state/challenge/session-cookie values.
Session cookie: Secure, HttpOnly, host-only, path `/`, lifetime >0 and <=900 seconds.
The observer follows zero redirects and performs zero logins. Missing/bad TLS,
replayed values, ambiguous parameters, wrong destinations and deadline overruns
must fail. Live execution remains NOT RUN without a fixture; callback, refresh,
per-user gateway metering and history/trace authorization remain separate E6/J5 gates.

### E6/J5 durable refresh store prerequisite

Run `tests/e2e/documentdb/refresh-probe.mjs` through the disposable hosted-gateway
fixture after standby promotion. Two independent clients must yield exactly one
refresh owner and one delivery winner; stale owners have zero successful writes
after takeover. Once logout is durably requested, zero new delivery claims may
succeed; release and revocation must finish within 5 seconds. A different session
remains unaffected. The complete refresh contract, including cleanup, is bounded
by 120 seconds; both storage probes and promotion remain within 240 seconds.
Pinned upstream schema/method/index-retry sources are hash-verified before import.
This prerequisite does not execute Keycloak refresh, token encryption, TTL deletion
or complete application logout. See the EN/RU document-store contract runbook.

### J4 MLflow artifact transport prerequisite

The offline MLflow migration qualification launches the actual unprivileged HTTP
server with S3 artifact proxying enabled. One public artifact uploaded through
HTTP must produce exactly one object in the dedicated loopback TLS bucket/prefix;
HTTP download must reproduce the exact bytes. The wire fixture independently
validates SigV4 scope, signature, timestamp (within 60 s) and payload/checksum, with
zero rejected wire requests and observed S3 PUT/GET. HTTP artifact responses and
wire bodies are capped at 32 KiB; HTTP artifact socket timeout is 5 s. Unit cases
reject method/path/body/header corruption and malformed/oversized chunk framing.
All phases remain inside the existing 480 s disposable fixture. This is an SDK/wire
prerequisite, not live organization storage/IAM/durability/rotation acceptance.

The tracking/registry profile must also disable MLflow's embedded AI Gateway.
Within the same HTTP fixture, model discovery and chat routes must return an
explicit 501 disabled result (two requests), while tracking/registry/S3 checks
continue passing. A 404, transport failure or successful fallback is not denial
evidence. Remote assistant remains explicitly disabled; complete assistant/proxy
and other MLflow HTTP surfaces are separate qualification gates.

### J4 API qualification asset boundary

The MLflow API-only qualification image must remove the exact reviewed UI tree
(426 files / 27,445,774 bytes / pinned manifest SHA-256), retain all 101 notice
files and fail closed on source drift, symlinks or inventory overflow. The
HTTP root must show the bounded upstream missing-UI diagnostic; the static index
and excluded font return 404; all existing tracking/registry/S3
and gateway-denial tests still pass within the 480-second fixture. This does not
qualify a production UI or the full image license inventory.

### J5 saved-answer journal prerequisite

Run `tests/e2e/history/postgres.sh` in the builder with an outer **300-second**
limit. PostgreSQL/TLS tests must retain zero bodies for off, reject reads for
hashed, and roundtrip encrypted-full only for the bound owner/system and approval.
Reusing a record ID must not overwrite content; swapping ciphertext between two
records must return zero answer bytes. Audit insertion failure must roll back the
content row. Expiry or key tombstoning during read-audit persistence must prevent
release. All source references (including the uncited fixture input) are checked
before and after audit, with grant/policy changes denied. Unit gates: 30-second
operation deadline, 64 KiB question, 256 KiB answer, <=100 references, <=1 MiB
envelope. See [journal contract](../../docs/workbench-history.md).

These are storage/read-boundary tests with a test crypto adapter and controlled
source/grant authorities. LibreChat write/read wiring, real policy/source adapters,
OpenBao deployment and live application acceptance remain separate J5 gates.

### E5 HTTPS history source check

Builder race tests for `internal/workbench/history`, `service` and `rag` cover
real TLS handler calls with all saved references, revoked uncited sources, wrong
identity/route/CA, duplicate or missing response bindings and replayed `204`.
Limits: 30-second deadline, 32 KiB bearer, 100 references in 256 KiB; zero successful
releases after denial or replay, zero redirect follows and no decision caching.
Deployment and full LibreChat history acceptance remain NOT RUN.

The journal PostgreSQL driver also exercises the trusted RAG generation writer:
exactly one encrypted record for a successful grounded answer, both cited and
uncited references retained, citations restored, zero additional writes for five
browser-forged authority/provenance fields, and zero readable content after an
uncited source is revoked. Service tests require zero released answer/receipt on
storage failure, missing AI-system binding or post-save source/config changes.
The same 300-second fixture and 30-second request budgets apply. This is not a
LibreChat route or production command deployment test.

Shared local recorder source checks alternate Alice/Bob/Alice: five index calls,
six metadata events with the correct actors, and zero cross-tenant/knowledge-base
index calls. Post-audit ACL revocation, changed configuration, audit failure and
cancelled contexts must all deny acknowledgement. No user bearer is retained.
