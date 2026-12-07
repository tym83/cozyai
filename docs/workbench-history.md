# Saved-answer journal

`internal/workbench/history` implements the server-side storage/read boundary for
saved chat answers. It uses the existing PostgreSQL content journal and OpenBao
transit interface. It is **not yet connected to LibreChat's persistence routes**;
stock LibreChat still must not be deployed with a claim that its history is
protected. Langfuse integration and the complete application write-path audit
remain separate release gates.

The adapter that calls `Save` must be part of the trusted generation pipeline.
It supplies the freshly verified Keycloak principal, question, completed answer,
knowledge-base name and **every generation input reference**, including uncited
chunks. A browser-provided answer, owner or selected reference subset is not a
trusted write. Empty provenance is permitted only for a plain chat answer that
used no retrieval; unknown provenance must never be represented as empty.

`Journal.Policy` must read the Kubernetes-owned AISystem policy, including tenant,
immutable UID, mode and retention, on every call. The adapter must enforce the
organization's risk/retention requirements before returning that policy. The
journal additionally bounds non-off retention to 1 day–10 years and rejects policy
changes during an operation. It never stores configuration in PostgreSQL.
`Sources` must verify the current knowledge-base configuration (including
suspension/removal) and exact complete source identities/content digests against
all replicas. The existing `/v1/references/authorize` service is a building block;
its successful response is not a reusable access grant. Correct runtime wiring
of these adapters is still required.
AppCluster adapters must use local trusted projections or public HTTPS management
ingress with token authentication, never cross-cluster pod/Kubernetes API access.

## Storage and access

- `off` persists metadata audit only, with no body and no readable record handle.
- `hashed` persists a keyed digest of the bound envelope, not recoverable text.
- `encrypted-full` persists an encrypted envelope containing the immutable record
  ID, tenant, subject, system UID, question, answer and full provenance.

A fresh UUID binds the envelope to its database row. `contentlog.WriteRecord`
commits the body and write audit atomically, rejects reuse of an existing record
ID and prevents rebinding a system UID to another tenant/name. Key tombstones and
record expiry are enforced by the underlying content store. Failed acknowledgement
can leave a retained record if a permission/policy change wins after persistence;
no handle is returned on failure. This is not an exactly-once generation protocol.
A rolled-back write can leave a transit key created before the SQL failure.
Deletion fences the UID first and deletes its deterministic key even if no key row
was committed; remote deletion failures remain retryable without allowing recreation.

`Read` accepts only the opaque record ID and a content-log-access approval
reference. The caller must supply an authenticated principal outside request JSON.
The authorizer must independently validate the approved four-eyes request from
trusted state; a supplied approval name is not authority. Before decryption the
journal requires a grant with more than 30 seconds remaining, bound to actor,
tenant, request and system UID.
After decryption it checks envelope/row binding, owner, system and complete source
ACLs. It durably audits the read, then checks sources, current policy and approval
again, then rechecks record expiry/key deletion before returning the buffered result.
There is no streaming, list, export,
share or operator-impersonation API in this component.

The operation deadline is 30 seconds; principals require more than 30 seconds of
remaining validity. With the existing source ACL age ceiling of 14 minutes this
preserves the 15-minute revocation budget. Input limits are 64 KiB question,
256 KiB answer, 100 unique references and a 1 MiB serialized envelope. Missing
source authorization, malformed stored envelopes, audit failure, revoked grants,
policy changes and deadline expiry return no answer. Errors contain no content.

## Verification

Run only in the workshop builder (or CI):

```sh
export WORKBENCH_PG_ROOT=/data/workbench-tools/documentdb-1.2/probe-root
timeout 300 sh tests/e2e/history/postgres.sh
```

The driver creates a private PostgreSQL 17 instance on loopback with TLS/SCRAM and
an ephemeral CA; it does not connect to a tenant database. It runs content-store
and history tests with the race detector, followed by vet. The history integration
fixture uses authenticated AES-GCM encryption behind the same Crypto interface;
production uses OpenBao transit, whose transport/key tests remain separate. CI's
Postgres job also discovers these tests by their `TestPostgres` names.

Coverage includes off/hashed/encrypted modes, immutable records, ciphertext swapping,
owner/system/tenant binding, complete uncited provenance, grant/source revocation
while audit is persisted, audit rollback, retention and destroyed keys. Unit tests
cover unknown/trailing/oversized envelopes, input limits and empty results on denial.
This does not establish a deployed LibreChat history flow, real source/approval
adapters, organization backup/key rotation or live stand acceptance.

## HTTPS source authorization

`RemoteSources` implements the source check against the existing RAG service.
Construct it separately for each request with the current user's bearer token,
the trusted identity verifier, an explicit TLS transport and a provider-owned
route resolver. The resolver must reject missing/suspended knowledge bases; it is
called again after the response. Only HTTPS origins are accepted, redirects are
refused, and tokens (maximum 32 KiB) never appear in JSON or errors. The verified
token must match the caller's subject, tenant, group set and validity window.

Each POST sends at most 100 references in 256 KiB and a fresh UUID in
`X-CozyAI-Authorization-Nonce`. A successful empty `204` must contain exactly one
matching nonce, `X-CozyAI-Knowledge-Base`, `X-CozyAI-Tenant`,
`X-CozyAI-Subject-SHA256` and `Cache-Control: no-store`. Missing, duplicate or
mismatched bindings, replayed responses, redirects and expired identities fail
closed. These headers are response bindings, not reusable grants. The server
accepts older clients without a nonce; the history adapter always requires one.
The adapter has a 30-second deadline and caches no authorization decision.

TLS integration tests exercise the real RAG HTTP handler and simulated Qdrant
responses, including uncited references, revocation and replay. They do not prove
production route projection, Keycloak provisioning or LibreChat wiring.

## Trusted RAG generation writer

The RAG HTTP handler can use a server-configured `service.AnswerRecorder`.
`Journal.RecordAnswer` implements it: the service assembles the question, grounded
answer, citations and complete source digests directly from its generation inputs.
Browser JSON cannot supply an owner, answer, provenance, AI system or record ID.
Every policy read is bound to the AI-system name in provider-owned knowledge
configuration. Citations must be unique IDs from the complete reference set and
are retained inside the encrypted envelope; uncited inputs remain mandatory ACL
checks. Older envelopes without citations remain readable.

When a recorder is configured, every successful answer must be persisted before
release. Failure returns a content-free `503`; no answer or record ID is sent.
After persistence the handler rechecks source access, then its normal durable
release audit, configuration, identity and deadline gates. A later release failure
can leave an inaccessible-to-this-response retained record, as with `Save`.
`off` returns no record ID; other modes may return `saved_answer_id`, which is not
a read grant. `include_references` still controls only response metadata, never
the provenance retained by the writer. Search calls do not create answer records.

This is an injectable server integration, not enabled storage in the deployed
workbench command. Production still needs policy/storage/approval configuration,
a current local source adapter or a request-scoped remote adapter, and LibreChat
route coverage. Never place a user-specific `RemoteSources` instance in a shared
multi-user recorder. The PostgreSQL fixture uses one explicit test principal;
it exercises the real RAG generation/reference handlers, journal and encrypted
store, with modeled gateway/Qdrant responses and test encryption (not OpenBao).

Upgrade all journal readers before enabling citation-bearing writers: older strict
readers reject the new optional field. A rollback to those readers must disable
new writes and will not read citation-bearing records; do not erase citations to
make a downgrade appear compatible.

## Local source checks for shared recorders

`service.Server.AuthorizeReferences` implements `Journal.Sources` for a recorder
inside the organization RAG process. It takes the authenticated principal on every
call and holds no user bearer. Both this adapter and the HTTP reference endpoint
use the same configuration, two all-replica source checks and durable audit logic.
The local entry point additionally binds the requested knowledge-base name and
tenant before index access. Configuration is re-read after audit, and cancellation,
suspension, mismatched scope or failed audit prevents acknowledgement.

Set `journal.Sources = ragServer` when composing this in-process integration.
This does not grant the journal authority to authenticate browser JSON: the RAG
handler must still verify the current token before invoking the recorder. Tests
alternate Alice/Bob/Alice against one shared server, verify separate audit actors,
and change source ACL/configuration during audit. The PostgreSQL generation
fixture uses this local adapter; separate TLS tests cover the remote adapter.
