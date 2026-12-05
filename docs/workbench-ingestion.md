# Durable ingestion state

`internal/workbench/ingestion.Queue` stores synchronization metadata in the
organization's Cozystack Postgres database. It is a foundation for the source
pipeline; connector discovery, isolated-parser staging, workers and controller
wiring are still pending. `AIKnowledgeBase` must remain `IngestionPending`.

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

This is database fencing, not a distributed transaction with Qdrant. A future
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
