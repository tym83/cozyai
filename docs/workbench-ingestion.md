# Durable ingestion state

`internal/workbench/ingestion.Queue` stores synchronization metadata in the
organization's Cozystack Postgres database. It is a foundation for the source
pipeline. S3 discovery, the processor and Kubernetes parser staging are supplied;
the worker executable and scheduler are supplied. Controller deployment and durable progress probes are wired. Other connectors remain pending.

Provision a dedicated database/role and a TLS connection with server identity
verification. A migration Job calls `Migrate` before workers start. An advisory
transaction lock serializes installation. Reader/retrieval pods must not receive
these database credentials. Schema upgrades require explicit migrations. The queue
does not add configuration tables to the platform management database.

The row key is tenant, knowledge CR UID, source name and document identity. Only
source revision, generation, attempt UUID/count, state and scheduling timestamps
are persisted: no document bytes, parser output, credentials or cached ACL grants.
Knowledge recreation cannot reuse the old UID's jobs. Every operation includes
its configured tenant, even with a dedicated organization database.

`Enqueue` coalesces duplicate pending notifications. Changed source revisions or
completed synchronization requests advance the generation. `Claim` atomically
uses `FOR UPDATE SKIP LOCKED` and a new UUID, with a five-minute deadline measured
by PostgreSQL time. Ten racing claimers get at most one lease for a row. A changed
revision does not clear an active lease or start an overlapping worker early.
`Check` and `Finish` reject expired, superseded and foreign-tenant attempts.

Failed attempts retry with exponential backoff bounded at 300 seconds; after
eight attempts the row is retained as failed. Crashing on the last attempt also
becomes failed when claiming resumes. A new synchronization request may requeue
failed rows. Completion keeps the row so the next periodic source/ACL refresh
advances its generation. No errors or exception bodies are stored.

This is database fencing, not a distributed transaction with Qdrant. The
worker must cancel before lease expiry, check ownership before external effects,
revalidate source version/effective ACL after parsing, and preserve the source
ACL timestamp on every chunk. `Check` cannot retract an already in-flight index
request. A lease or retry must never refresh an ACL grant. Pipeline integration
must demonstrate the 900-second revocation ceiling before reporting readiness.

Run `go test ./internal/workbench/ingestion`. `TestPostgresDurableQueue` additionally
requires `COZYAI_TEST_PG_DSN`; CI's existing Postgres job supplies it. Tests use a
unique disposable schema and cover competing claims, restart, tenant isolation,
stale generations, lease expiration, retry delay/exhaustion and periodic refresh.
No local database/container is required for the validation-only tests.

## S3 source adapter

`connectors.S3` now provides bounded discovery, immutable-version fetch and fresh
source authorization. Runtime/controller wiring is still pending. It uses the
existing Apache-2.0 S3 client library; no MinIO server is deployed or required.

The provider supplies a fixed HTTPS endpoint/region/bucket/prefix, a reader
credential and a mapping from fully qualified Keycloak groups to **separate,
source-scoped S3 identities representing those groups' effective rights**. These
identities must carry the corresponding S3/KMS policies; do not map a broad
administrator/ingestion credential to a group. The adapter rejects using the
reader access key as a group identity. Source owners must maintain the mapping
through their identity provisioning process. Arbitrary client-supplied mappings,
object tags and `x-amz-meta-*` values are never authority. Source grants come from
successful reads as the mapped source identity, including explicit IAM/bucket
policy denies and KMS decrypt checks, rather than approximating policy JSON.

Authorization performs a one-byte GET of the exact version for each mapped group,
not just HEAD (HEAD does not establish KMS decrypt permission). AccessDenied and
missing versions deny that group. Transient/authentication failures invalidate
the snapshot; they do not renew old grants. The ACL timestamp precedes all probes.
A group identity's credentials are never returned in snapshots or sent to Docling.
The fixed destination transport rejects cross-host/protocol redirects and disables
proxy inheritance. Server certificate verification is mandatory.

Objects must have a non-null immutable version ID. Discovery streams at most
1,000 names per call using a lexical cursor; persist the cursor only after queueing
all references. An incomplete inventory must never be used to infer deletions.
Fetch supports PDF/DOCX/HTML/Markdown, bounds input to 16 MiB, computes SHA-256, and
checks that the current version is unchanged after download. Permissions must be
read again after parsing before indexing. Empty grants or empty objects return
no content and represent revocation. Source authorization is bounded to 60 seconds
and at most 128 mapped groups per adapter; partition larger sources explicitly.
These restrictions are deliberate supported-source constraints, not evidence of
compatibility with every S3 policy or identity deployment.

HTTP tests use actual signed S3 client requests against a TLS fixture: positive
access, group revocation, spoofed metadata, changed/null versions, size limits,
source timeout, credential/destination isolation and discovery cursor completion.
Live IAM/KMS and source provisioning acceptance remains not run. SharePoint,
Confluence and uploads are not implemented by this adapter.

## Processor boundary

`Processor.Once` connects a durable claim to source fetch, isolated parser output,
fresh authorization and the existing gateway/index ingestion interfaces. The
binding resolver must read current Kubernetes configuration and supply a revision
covering the CR, provider settings and referenced credential/config versions.
The processor checks that revision again before index writes. Job tenant identity
must match the processor, source ACL and organization queue.

Only attempt ID, format, SHA-256 and bytes cross the `IsolatedParser` interface.
No group, credential or source URL is sent. The adapter must return output from a
completed sandbox Job and clean owned staging resources when its stream closes.
The processor closes that stream before source reauthorization/embedding. It
rejects changed source versions, incorrect hashes, foreign ACLs and parser-created
ACL fields. No bytes from a failed source/parser enter returned errors.

Before each upsert the writer checks its lease and current configuration, probes
source authorization again and compares effective groups. Changed grants revoke
derived content and fail the attempt. Fresh probes never replace the original
chunk ACL timestamp. Empty grants revoke without embedding. Processing has a
270-second deadline measured from before claim acquisition; finishing uses a
separate bounded context but may not extend the database lease.

This processor is tested with adversarial adapters and used by the worker executable. Controller deployment is still missing. It is not yet a deployed ingestion service, and must not set
`AIKnowledgeBase.Ready` true.

## Kubernetes parser staging adapter

`KubernetesParser` now implements the processor's parser interface using the
organization AppCluster resolver and existing sandbox Runner. It resolves and
pins the destination once per attempt, atomically reserves a fresh namespace,
stages input over a Kubernetes **exec stdin** stream, deletes the staging pod
before starting the parser Job, and reads output only after JobComplete. A
separate read-only output pod sends JSON over **exec stdout**, not pod logs.
The pod entrypoint only waits; neither documents nor source URLs enter Pod specs,
ConfigMaps, environment or ordinary container stdout. API exec access to these
private attempt namespaces must be restricted to the trusted ingestion service
and approved break-glass operators.

The pinned parser image includes `/transfer.py`: regular-file/single-link checks,
16-MiB bounded input, SHA-256 validation, fsync and atomic non-overwriting input
publication, and bounded output reads. Format/digest/attempt identifiers are
validated before staging. Runtime pods retain the sandbox runtime, restricted
security context, no service token and deny-all policy. Admission changes to
execution code, mounts, credentials or security context fail closed. The original
spec is preserved separately from API Create responses when comparing readback.

Output Close removes and waits for the owned namespace; errors also invoke cleanup
with an independent 60-second deadline. Existing namespaces are never adopted or
deleted. Parser operations have their own 240-second deadline. Source credentials
remain in the trusted worker. Controller wiring remains before the supplied worker constitutes a deployed pipeline.

## Durable inventory checkpoints

`BeginDiscovery` resumes a source's lexical cursor after restart. `CommitDiscovery`
enqueues up to 1,000 references and advances that cursor in one PostgreSQL
transaction. Any failed insert rolls back the whole page. Competing discoveries
can fetch the same page, but only one can commit the expected cursor/generation.
Configuration revision changes invalidate outstanding pages and restart the scan.
The revision must include source scope and credential/config versions; it is not
an ACL grant. No credentials, document bytes or permissions enter checkpoints.

A completed inventory schedules the next pass using database time (30–600 seconds).
Completion does not delete unseen documents or renew their grants; authoritative
source checks and the existing 14-minute grant expiry remain necessary. Failed or
interrupted discovery cannot be interpreted as source deletion. Inventory completion
also does not mean processing succeeded or that the knowledge base is Ready.
The executable scheduler is supplied; controller integration remains pending.

CI Postgres tests cover restart, duplicate/stale-page rejection, configuration
replacement, transaction rollback after a partial page, database-clock scheduling
and cross-tenant rejection. These are implementation tests, not live source
revocation acceptance.

`Inventory.Once` connects these checkpoints to the S3 discovery interface with a
60-second page deadline and a second configuration check before committing. Source
and database errors are reduced to a fixed diagnostic without response bodies.
`Queue.KnowledgeUID` confines a per-knowledge worker's claims and mutations to its
CR identity. This is an additional scope restriction, not a replacement for
organization database isolation. The executable now supplies the scheduling loops.

## Crash cleanup boundary

The ingestion parser adapter marks its private namespaces for `Reaper.Once`.
The reaper resolves only the organization's AppCluster, considers namespaces
older than ten minutes, recomputes their tenant/knowledge/attempt identity, and
checks the attempt's lease using PostgreSQL time before deletion. A superseded
but still-live lease remains protected. Database failure prevents deletion.
Deletion uses UID and resource-version preconditions and is bounded to 100
namespaces per invocation. Standalone parser plans and stand-test namespaces
are not marked and are excluded. Finalizers are never forcibly removed.

The executable schedules the reaper every minute; controller deployment is still pending. A deletion request is not proof of completed namespace removal,
CSI backend erasure or crypto-destruction. Alert on terminating namespaces and
validate storage-class reclaim/encryption policy during stand acceptance.

## Ingestion audit

`Processor` now requires a durable audit sink before claiming work. It appends
metadata before source reads and before each index replacement/upsert, then records
processing completion or failure. Append failure stops the corresponding operation;
configuration and lease checks follow audit writes so a slow/full spool cannot
bypass their fences. Document paths, source names/revisions, content, groups and
credentials are excluded. A SHA-256 identity binds tenant, knowledge UID, source
and document; attempt IDs correlate the events. AISystem comes from the trusted
binding. Errors remain fixed diagnostics.

The executable supplies the shared durable AEP client with an exclusive process lock and delivery loop, as used by the retrieval service. This requirement is enforced at the processor boundary; ingestion's
retained-spool deployment remains pending. A processed event describes
index processing, not successful queue acknowledgement or Ready status.

Index document identities now hash tenant, knowledge CR UID, source name and
source-local document key. Two connectors containing the same path therefore
cannot replace or revoke one another's chunks. Source authorization still uses
the original source-local key; only trusted processor output receives the scoped
identity. The audit resource uses the same opaque identity. Experimental callers
of the earlier unscoped processor must rebuild their index before adoption; no
production ingestion deployment has yet been supplied by this branch.

## Worker executable (controller deployment pending)

The workbench image now also builds `/workbench-ingest`. It runs only with an
in-cluster service account; it has no workstation kubeconfig lookup or management
cluster fallback. The controller must deploy it in the resolved organization
AppCluster. `--config` points to a provider-approved projected ConfigMap JSON;
`--credentials` points to workload-local projected Secret files. Configuration
includes tenant/knowledge UID/name, AISystem, collection, gateway/Qdrant/audit
HTTPS endpoints, pinned parser/runtime/encrypted storage settings, embedding
settings and approved S3 sources/groups. Only S3 is currently supported by this
executable; unsupported connector kinds fail closed.

Credential file names are `database-dsn`, `gateway-token`, `qdrant-key`,
`audit-token`, `ca.crt`, `tls.crt`, `tls.key`, and `source-<name>.json`. Each source
Secret contains `reader` and `groups` identities; groups must exactly match the
provider projection. Sources receive CA trust but no gateway/Qdrant mTLS client
certificate. Gateway embeddings carry the ingestion service credential and tenant;
retrieval and notebook requests continue to require user credentials. No source
credentials enter parser pods.

The database URL must explicitly select `sslmode=verify-full`; every connection
fallback must also verify TLS. The runtime starts independent bounded per-source inventory pages,
a single bounded processor and minute-based orphan cleanup. Configuration and all
credential bytes contribute to an opaque revision. Changes stop the worker so
Kubernetes can restart it with fresh database/upstream/audit clients. Index schema
readiness is checked before processing; the worker does not initialize collections.
A retained audit spool uses an exclusive no-follow process lock, and delivery is
joined before the lock is released. The AEP endpoint must have public HTTPS trust
(or the pod's configured system trust bundle), as in the retrieval deployment.

Run the separate `--migrate` Job before starting workers. Migration needs only the
projected configuration plus `database-dsn` and `ca.crt`, not source/gateway/index
or audit credentials. Set `automountServiceAccountToken: false`: migration does
not initialize a Kubernetes client or require Kubernetes API access. Reader pods receive none of these ingestion credentials.
The controller deploys two worker replicas only after migration and active request
admission. Overall `AIKnowledgeBase.Ready` still requires verified source progress.
No worker was launched on the live stand during this change.

## Provider approval and schema preparation

The provider runtime ConfigMap accepts an optional `ingestion` array. Once this
array is nonempty, every reconciled knowledge base needs an entry matching both
its name and current Kubernetes UID. Recreating a CR requires new provider
approval. Each entry supplies `databaseSecret`, `gatewayTokenSecret`,
`parserImage` (digest), `runtimeClass`, `encryptedStorageClass`, and `sources`.
Each source has `credentialsSecretName` and a `source` object using the worker
source schema (`name`, `kind`, `endpoint`, `region`, `bucket`, `prefix`, `groups`).
The controller requires an exact match with the CR's source name, kind, Secret
reference and canonical `s3://bucket/prefix` URI. The provider controls endpoint
and fully qualified group mappings; the tenant CR cannot grant itself groups.
Duplicate or missing bindings fail closed and remove owned runtime resources.

After index initialization, the controller creates an immutable configuration
and a content-addressed migration Job in the resolved organization AppCluster.
The Job mounts only `database-dsn` from `databaseSecret` and `ca.crt` from the
provider trust Secret, without a service-account token. Explicit provider egress
must include the organization Postgres TLS destination. The Job has a 300-second
overall deadline and three retries; the migration transaction itself has a
60-second deadline. `JobComplete` is required; a succeeded Pod count is not enough.
`JobFailed` takes precedence over conflicting success conditions. Failed Jobs are
not silently replaced. Change the approved image/configuration or Secret reference
to create a new migration after correcting the cause. Moving to a different database
must use a new Secret reference, so an old successful Job cannot authorize it.

After these gates, the controller deploys the ingestion StatefulSet described
below. `Ready` stays false until durable source synchronization is verified.
Tests cover source substitution, CR recreation, minimal credentials, migration
ordering/completion and withdrawal through the actual reconciler with fake clients.

### Worker progress probes

`workbench-ingest --probe-live` and `--probe-ready` check only a fixed loopback
listener (`127.0.0.1:8081`), without loading credentials or using an HTTP proxy.
Responses contain status codes only and prohibit caching. No Service exposes the
listener. Cancellation rejects probes immediately; runtime shutdown joins all
worker loops and closes the listener.

Liveness requires configuration supervision within ten seconds and progress from
each task: an in-flight task may take at most seven minutes including independent
cleanup; an idle loop must resume within its interval plus ten seconds. Each task
invocation also gets a six-minute context deadline. Readiness additionally requires
a successful pass from every processing/discovery loop. A dependency failure
removes readiness while preserving liveness so outages do not cause restart loops.
Credential/configuration rotation removes health before task cancellation/join.

The synchronization loop additionally requires complete, fresh inventories and
drained source queues as described below. `IngestionRuntimeReady` reports the
current two worker replicas; overall readiness also requires current retrieval replicas.

### Controller-deployed workers

The controller creates two restricted worker replicas in the resolved AppCluster,
with separate retained 1-GiB encrypted-class audit PVCs, a PDB, node spreading and
loopback exec probes. The headless Service provides identity only, without ports.
Provider egress must explicitly include the AppCluster API, organization Postgres,
source, gateway, Qdrant and audit destinations. The shared knowledge NetworkPolicy
precedes both migration and workers; it never grants unrestricted egress.

Credentials are projected with explicit keys: database `database-dsn`, gateway and
audit `token`, Qdrant writer `api-key`, trust `ca.crt`, mTLS `tls.crt`/`tls.key`, and
`credentials.json` from each declared source Secret. Their projected filenames
match the executable contract above. No credential values enter ConfigMaps or
Pod metadata. Only the trusted worker has its Kubernetes service-account token.
Its base Role allows Lease CREATE (constrained by active admission) and GET/DELETE
of the two fixed slots; no namespace, Pod, Job, Secret or RBAC writes/reads beyond
that. The broker grants temporary session exec and isolation reads separately.

A changed configuration or Secret reference revokes the worker request binding
and scales old workers to zero. The controller waits for their Pods and replica
status to disappear before applying the replacement, including changes that need
a new schema migration. Secret value rotation is detected by the worker itself.
Withdrawal, suspension and deletion revoke request authority before workload
removal and parser cleanup. Foreign objects are preserved while owned workers
are still stopped. Audit PVCs survive scale-down/deletion and reject ownership or
storage-class conflicts; changing storage requires explicit migration.

`IngestionRuntimeReady` requires two updated, ready replicas of the current
StatefulSet revision. `Ready` also requires current retrieval replicas and successful durable source-progress
probes. Real envtest checks API acceptance of all rendered resources and
restricted PodSecurity acceptance of the worker template; it does not execute
StatefulSet controllers, mount Secrets/PVCs or connect to real sources.

### Durable synchronization proof

Worker readiness additionally queries the organization database every second with
an independent five-second deadline. A single statement requires a completed,
unexpired inventory for every configured source at the exact configuration and
credential revision, plus zero pending or failed document rows for those sources.
The predicates always include tenant and knowledge UID. Missing, partial, stale,
foreign or superseded inventory fails closed; a running claim is still pending.
The query exposes only a boolean and cannot renew an ACL grant. Expected pending
work clears readiness without emitting a diagnostic every second. Database errors
also clear readiness. Overall CR readiness requires current retrieval replicas and both current ingestion
replicas passing these probes. A later failure removes readiness on reconciliation;
serving authorization continues to enforce ACL expiry independently.
