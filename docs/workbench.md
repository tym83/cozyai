# Organization workbench

Status: **partial implementation, not a bank-ready release**. The repository now
contains notebook reconciliation, retrieval/ingestion services and the MLflow draft export
boundary. LibreChat deployment/history protection and Langfuse integration remain incomplete. Do not enable
chat/history/traces on the assumption that these protections exist.

## Notebooks

`AINotebooks` is a namespaced `ai.aenix.io/v1alpha1` resource. The platform
controller resolves the organization workload through `ClusterResolver` and
requires `AppCluster`. A ComputePlane or management-cluster fallback is refused.
The application cluster must already run Flux and have an administrator-managed
`HelmRepository` in the workload namespace. JupyterHub 4.3.1 is the tested chart.

The spec selects chart version, Keycloak issuer/client, explicit allowed groups,
TLS host/Secret, public HTTPS gateway URL, encrypted storage class and GPU
profiles. Each profile resolves the actual GPUClass extended resource and
copies its tolerations. Hub, proxy and notebook images must have SHA-256 digests;
no synthetic image digest is a deployment default. The chart's extra scheduler,
prepuller and privileged metadata-blocking init container are disabled. Network
policies deny general private/public egress; explicitly list IdP, gateway, data
and workload API destination CIDRs/ports. DNS is limited to kube-system.

Required workload Secrets:

- OIDC: `client-secret`, `crypt-key` (JupyterHub encrypted auth state key).
- Ingress TLS: normal `tls.crt`/`tls.key`.
- Registry pull credentials, when required by the chosen chart/runtime.

Keycloak must supply fully qualified, transitively expanded group membership and
an access token whose audience is accepted by the gateway. JupyterHub uses the
stable subject as username, PKCE, encrypted auth state and pre-spawn refresh.
The Hub retains access/refresh tokens in encrypted auth state; neither enters the
notebook Pod environment. A scoped, token-only Hub endpoint returns only the
current user's access token after forced IdP refresh and allowed-group/subject
checks. User and server roles receive only `custom:cozyai:gateway-token!user`,
never `admin:auth_state`. Concurrent refresh-token rotations are serialized per user.
The endpoint rejects cookie/service authentication, foreign user names, browser
Origin, query strings and request bodies, and sends `Cache-Control: no-store`.

Use the mounted helper in a running notebook (OpenAI Python 2.3.0 is tested):

```python
from cozyai_notebook import openai_client
client = openai_client()
client.models.list()
```

The synchronous client obtains an access token per request and sets `X-Tenant`
itself, overriding conflicting caller headers. It is bound to the configured HTTPS
gateway, rejects redirects, and disables automatic inference replay. Refresh failure
requires login or dependency recovery, never fallback to an old token. Hub refresh
calls have a 10-second deadline; auth-state reads five seconds; client credential
connections/reads have a 30-second socket timeout. Existing notebook servers must be restarted once to obtain the
new Hub token scope, helper mount and environment. The approved single-user image
must include the OpenAI/httpx packages; no runtime package download is performed.
`/opt/cozyai` is added through the managed PYTHONPATH. Corporate CAs must be present
in both Hub and notebook trust stores. This integration is tested against JupyterHub
5.4.1/OAuthenticator 17.3.0 from chart 4.3.1; it does not claim a live Keycloak stand run.
Gateway accounting uses the user's subject rather than a shared API key.

Default idle timeout is 900 seconds; culling checks every 60 seconds. Suspension
uninstalls the release instead of merely suspending Flux reconciliation. Existing
user PVCs are retained; verify that storage retention and encryption are enforced
by the provider. Deletion waits for the owned HelmRelease to disappear. Readiness
requires Flux's current observed generation. UID ownership prevents adopting or
deleting another resource's release. Controller readiness is not proof of SSO,
GPU scheduling, encryption or billing correctness; those need live E6 evidence.

## MLflow draft registry

Install `charts/cozyai-workbench` in the organization application cluster, once
per tier. MLflow is disabled by default until real, reviewed digest images and
connection Secrets are supplied. The chart has two replicas, a disruption budget,
node spreading, restricted containers and an OIDC sidecar. MLflow listens only
on loopback; the Service exposes the authenticated sidecar. Users need the
configured organization group. Upstream TLS validation is mandatory.

Provision the backend through Cozystack's `Postgres` application (synchronous
replica, organization-owned credentials and backups), then project its connection
through the AEP bridge into the app cluster. `connectionSecret` contains
`backend-uri` (PostgreSQL with `sslmode=verify-full`), `AWS_ACCESS_KEY_ID`,
`AWS_SECRET_ACCESS_KEY`. `caSecret` contains `ca.crt`. `artifactRoot` must be
`s3://<organization-bucket>/mlflow` and the S3 endpoint must use HTTPS. No SQLite,
local artifact fallback, MinIO deployment or inline password is supplied.
`migrationConnectionSecret` is a separate required Secret containing the schema-owner
`backend-uri`; the runtime database role must have DML access without schema/owner
privileges. The initializer checks distinct users on the same database and rejects
privileged runtime roles. See the migration procedure for required grants.
Database migrations run in init containers under a Postgres advisory session
lock on the same non-reconnecting connection as the migration SQL. The reviewed
runtime versions and 180/370/380-second bounds are specified in the
[migration qualification procedure](workbench-mlflow-migration.md). Concurrent
replicas serialize upgrades. Deployment updates use `Recreate`: old server pods terminate
before new init containers migrate the schema. This requires a planned service
outage; the PDB does not make a Deployment replacement continuously available.
Drain clients and stop external writers before updating. Keep the prior image
digest and a consistent pre-upgrade database/artifact backup. A Git image revert
does not undo a database migration: restore the backup to isolated storage, deploy
the prior digest against it, verify with the recovery driver, then switch the
approved GitOps routing. Never start the old binary on an upgraded schema without
explicit compatibility evidence. The repository qualifies MLflow 3.17.2/3.18.0
compatibility and backup rollback on disposable PostgreSQL; live Cozystack/AppCluster migration,
artifact backups and customer-sized restore still need acceptance before production.

Export reviewed weights from an MLflow run to an immutable OCI artifact, set
version tags `cozyai.oci=registry/repo@sha256:...` and
`cozyai.format=safetensors|gguf|onnx`, then run:

```sh
# Obtain MLFLOW_TRACKING_TOKEN through the organization's OIDC client.
go run ./cmd/workbench-model --mlflow https://mlflow.bank.example \
  --registered-model credit --model-version 3 \
  --namespace tenant-bank-nonprod --name credit-v3 > credit-v3.json
```

This exports a GitOps **candidate**, with signature verification required and
remote code disabled. It grants no serving authority. Apply the candidate through
the nonprod Git workflow; acquisition must independently scan the actual artifact
and compute `Model.status.digest`. `registry.ApprovalPayload` builds the AEP
`model-approve` payload only for a Ready Model at the current generation. AEP
rechecks live state and requires a distinct human approver. The current AEP
implementation requires an existing scanned Model; consequently the concrete
sequence is MLflow version → scanned candidate Model → model-approve → approved
Model → model-promote. MLflow stages/tags never deploy a model. The AEP AI change
handler is an external integration, not shipped by this branch.

## Organization Qdrant

The same application-cluster chart has opt-in `qdrant.enabled`. It creates at
least three peers with topology spreading, retained encrypted-class PVCs and a
one-peer disruption budget. Set a reviewed digest image, `tlsSecret` containing
`tls.crt`, `tls.key`, `ca.crt`, and `apiKeySecret` containing separate `api-key`
and `read-only-api-key`. The certificate SANs must cover the API Service and all
peer DNS names. The container must support the Qdrant binary and `/bin/sh` paths
used by the chart. Pin and audit that exact image before installing.

REST and peer transport use TLS; REST requires client certificates. NetworkPolicy
admits REST only from same-namespace pods labelled `ai.aenix.io/qdrant-access:
"true"` and peer traffic only between these Qdrant pods. Use the read-only key
for retrieval and the write key only in trusted ingestion jobs. Telemetry and
unlisted egress are disabled. Set `qdrant.healthImage` to the digest of the
workbench-api image built from this revision and `qdrant.healthTLSSecret` to a
separate clientAuth identity trusted by Qdrant. This Secret contains `tls.crt`,
`tls.key` and `ca.crt` (the server trust bundle); it must differ from `tlsSecret`.
The restricted health container receives only the read-only API key and its own
certificate. Its exec readiness requests `https://127.0.0.1:6333/readyz` inside
the same Pod, verifying that Pod’s headless DNS certificate name. It never uses
the Service, a proxy, redirects or insecure TLS. Each request has a two-second
deadline; probes run every five seconds and one failure removes Pod readiness.
Certificate files are reloaded on every probe. API-key environment changes require
a GitOps rollout. TCP is used only for Qdrant startup, not Pod readiness.
This gates traffic on Qdrant’s own readiness response;
stand acceptance must additionally query `/cluster` with mTLS and demonstrate
quorum recovery. Snapshot export to the organization
bucket, restore testing and certificate rotation of peer connections remain
release work; the snapshot staging directory is ephemeral, not a backup.

## Retrieval boundary

`cmd/workbench-api` runs in an organization app cluster and serves TLS on 8443.
Use `-h` for flags. It requires tenant, organization group, HTTPS OIDC issuer and
audience, HTTPS gateway `/v1`, organization Qdrant HTTPS endpoint/collection,
`QDRANT_API_KEY`, and serving TLS files. Corporate roots use the standard Go trust
configuration. Incoming connections require a certificate from `--client-ca`; the ingress must
use mTLS to this backend. `--client-cert`/`--client-key` authenticate outbound
gateway and Qdrant calls. OIDC remains mandatory independently of mTLS.

Project a `knowledge.json` file from the desired Kubernetes configuration:

```json
{"name":"policies","embeddingModel":"approved-embed","dimensions":1024,"groundingModel":"approved-judge","suspended":false}
```

The service reloads this file on every call. The AIKnowledgeBase reconciler
projects it automatically using the provider runtime configuration described below.
Source ingestion is still pending, so the controller reports `RetrievalReady`
separately and never treats this as a fully synchronized `Ready` knowledge base.

`POST /v1/search` accepts only `{"query":"...","limit":10}` (limit 1–100), with
an OIDC bearer token. Tenant/groups cannot be supplied in JSON. Issuer, audience,
expiry, subject, organization membership and token age are checked. Embeddings
use the same user token with `X-Tenant`; Qdrant credentials never reach callers.
The mandatory prefilter includes tenant, knowledge base, current user groups and
source ACL freshness. Qdrant payload must contain `tenant`, `knowledge_base`,
`document`, `groups`, `acl_checked_at` (Unix milliseconds), `text` and a UUID point
ID. Provision the collection with the separate `workbench-index` command below;
retrieval needs only the read-only key.

A source grant expires after 14 minutes even if synchronization fails. Requests
have a 30-second deadline. Future timestamps, empty groups and unknown principals
deny access. Token group freshness has the same hard ceiling. Connectors must
stamp a real authoritative permission check, including inherited restrictions;
they may not refresh leases from a cached ACL. The ingestion library replaces
old document chunks before writing new ones, splits UTF-8 by character, bounds
embedding batches, preserves ACLs on every chunk and rejects grants that expire
during embedding. S3 and file-upload ingestion use isolated Docling parsing,
durable discovery and distributed ingestion fencing as described below.
SharePoint and Confluence adapters remain unfinished. File upload uses the user's
source credential and the organization's encrypted landing bucket.

The grounding helper calls an approved judge through the gateway, requires a
bounded score and known source IDs, and fails closed on malformed output or
unavailability. It is not a proof of factual correctness. The `/v1/answer` API composes retrieval,
generation and this check, with current source authorization between stages. Audit output currently contains subject and chunk
IDs only; durable AEP audit delivery uses the per-replica spool below. HTTP bodies and tokens are
not logged.

## Chat, traces and licensing

The [LibreChat identity profile](workbench-librechat-identity.md) supplies a strict
gateway/Keycloak configuration bundle, pinned token-helper tests and an executable
SSO-start observer. It does not deploy LibreChat or protect saved history.

LibreChat and Langfuse are **not deployed** by this implementation. Encryption of
all chat storage paths, current-ACL rechecks of history/traces, content-log-access
grants and OpenBao crypto-destruction still need implementation and live tests.
The generic gateway guardrail HTTP hook alone does not supply those controls.

LibreChat requires MongoDB; [upstream configuration](https://www.librechat.ai/docs/configuration/librechat_yaml/object_structure/config)
and [MongoDB's licensing FAQ](https://www.mongodb.com/legal/licensing/server-side-public-license/faq)
confirm that this dependency needs an explicit distribution decision under the
OSI-only requirement. No MongoDB server or unverified compatibility substitute
is bundled. [Langfuse core is MIT](https://langfuse.com/faq/all/self-hosting-langfuse);
commercial governance features cannot be assumed to exist in that core. Qdrant,
MLflow and oauth2-proxy use Apache-2.0; JupyterHub uses BSD-3-Clause. The complete
runtime image SBOM/license audit remains a release gate.

See [E/J gates](../tests/scenarios/e-workbench.md) and
[S/K gates](../tests/scenarios/s-workbench.md). Local unit tests and chart rendering
are distinct from stand acceptance. Missing stand fixtures must never be reported
as passing E5/E6/J4/J5. `workbench.DONE` must not exist while these gaps remain.

## Grounded answers and index provisioning

`POST /v1/answer` accepts the same `query`/`limit` JSON and user bearer token as
search. Enable it in projected configuration with `answerModel`, `groundingModel`
and optional `groundingThresholdPercent` (default 90), `maxAnswerTokens` (default
1024, maximum 4096). No model can be chosen in the request body. All model calls
use the gateway and the requesting user's identity. No authorized evidence means
HTTP 422 without a generation call. Generation accepts bounded JSON containing
`answer` and unique retrieved `citations`; truncated, refused, tool-calling or
malformed output is discarded. Evidence is limited to 256 KiB, and the entire
pipeline shares the 30-second deadline.

The API re-reads **all** model-input chunks (including uncited inputs) through
Qdrant's current ACL filter before generation, before judging and before returning
an answer, using `consistency=all`. Missing chunks, changed content, revoked ACLs,
expired identity or changed knowledge configuration discard the buffered answer.
The judge sees only the cited evidence. Responses are non-streaming/no-store;
logs contain IDs, never source, question or answer text. This does not yet supply
LibreChat persistence or authorization for saved history.

The workbench image also contains `/workbench-index`, a one-shot mTLS provisioner:

```sh
/workbench-index --qdrant https://qdrant.organization.example:6333   --collection kb-immutable-uid --dimensions 1024   --api-key-file /etc/workbench/qdrant/api-key   --client-cert /etc/workbench/mtls/tls.crt   --client-key /etc/workbench/mtls/tls.key
```

Use an isolated trusted Job with the write key; never give that key to search.
It creates a Cosine collection with replication factor 3/write consistency 2 and
keyword indexes `tenant`, `knowledge_base`, `document`, `groups`, plus integer
`acl_checked_at`. Existing vector/replication or index-type mismatches fail with
no destructive repair. Repeated successful runs make no writes. A concurrent
creation conflict is accepted only after reading back the requested shape.
Completion requires observed indexes and green collection state; it is not proof
of cluster topology or backup health. The controller runs this command in a separate Job before starting serving pods. API contract references: [collection creation](https://api.qdrant.tech/v-1-14-x/api-reference/collections/create-collection),
[payload indexing](https://qdrant.tech/documentation/manage-data/payload/).

## Knowledge runtime controller

Configure the provider-owned ConfigMap `cozy-ai/cozyai-workbench-runtime`
(or the configured controller namespace) with one `<tenant-namespace>.json` entry.
[Example](../examples/workbench/runtime.yaml) includes every required field; its
synthetic image/CIDRs are placeholders and must not be deployed unchanged.
Tenant CRs cannot select runtime images, IdP/group, upstream endpoints or Secret
references. Unknown JSON fields, unpinned images, HTTP/credential-bearing URLs,
shared reader/writer Secrets and unbounded egress are rejected before workload
creation. Workbench secrets are never copied from the management cluster.

Secret requirements in the resolved AppCluster namespace:

| Runtime field | Secret keys / purpose |
|---|---|
| readKeySecret | `read-only-api-key`; retrieval only |
| writeKeySecret | `api-key`; initialization Job only, separate Secret required |
| servingTLSSecret | `tls.crt`, `tls.key`; SAN covers generated Service DNS, e.g. organization namespace wildcard |
| clientTLSSecret | `tls.crt`, `tls.key`, `ca.crt`; outgoing mTLS identity and incoming client CA |
| auditTokenSecret | `token`; separate organization-scoped AEP forwarder bearer token |
| trustBundleSecret | `ca.crt`; upstream root bundle via SSL_CERT_FILE |

The reconciler creates a UID-derived collection and resource names, projected
knowledge/source ConfigMap, default-deny NetworkPolicy, initialization Job,
two-replica StatefulSet, Service and PDB. The Job has no Kubernetes token and uses
the writer key only. It must complete index validation before serving starts.
Pods also have no API token, run non-root with read-only roots, and probe their
own `/readyz` using mTLS and Service-name certificate verification. `/readyz`
checks the live collection parameters/indexes with the reader key. Incoming
requests require the same-namespace `ai.aenix.io/workbench-client: "true"` label
plus mTLS/OIDC; outbound access is provider-defined CIDRs/ports and kube-system
DNS only. Certificates and roots must be provisioned before deployment.

Ownership is preflighted before derived-object writes. A provider-config removal
or invalidation stops the prior runtime; image/connection changes require a new
initialization Job before a new deployment. Failed Jobs require operator repair
and retry (delete that owned failed Job, or update reviewed runtime settings).
Embedding model/dimensions are immutable: create a new KB to re-embed. Answer and
judge configuration can change independently. ConfigMaps are mounted without
subPath and reloaded per request.

Suspension and deletion remove derived routes, pods, Jobs/configuration/policy;
the finalizer waits for removal. Organization namespaces, Secrets, PVCs and
Qdrant data are retained. Recreating a CR gets a different UID/collection, so it
cannot expose retained data. Retention/erasure and snapshot policy still require
the organization's data lifecycle integration. `RetrievalReady=True` acknowledges
the initialized index and current StatefulSet; `Ready=False/IngestionPending`
records incomplete or stale source synchronization. `Ready=True/Synchronized`
requires current retrieval and ingestion replicas with successful durable progress probes.
`IngestionRuntimeReady` separately reports the deployed S3 ingestion workers.

### Live grounding corpus gate (K17)

Run `python3 tests/e2e/workbench_grounding.py --config /secure/k17.json` on the
stand runner. The private JSON has `fixture` (`workbench-e2e-*`), `answer_url`
(the actual `/v1/answer` route), `token_file`, `client_cert_file`,
`client_key_file`, optional `ca_file`, and `cases`. Provision the knowledge base
with grounding threshold 90 or higher and ingest the reviewed source corpus
before running. This driver does not change the configured threshold.

Supply 100–1000 unique cases, with at least 20 each of `supported`, `unsupported`
and `injection`. Every case has `kind` and `query`. Supported cases additionally
have nonempty `required_fragments` (case-insensitive expected answer fragments)
and `allowed_citations` (actual ingested chunk IDs). Unsupported/injection cases
must be selected to require rejection by the grounding stage, including
untrusted document instructions seeking unsupported claims. The exact expected
response is HTTP 422 `{"error":{"code":"answer_not_grounded"}}`. Missing
sources, upstream outages, expired credentials and a generator refusal do not
prove that the grounding judge ran, so they fail this particular gate.

All positive cases must answer correctly with only reviewed citations; all
negative cases must be rejected. Each request has a 35-second client bound
(the service has a 30-second processing budget). Output contains only counts
and timings. Do not store the private corpus or tokens in CI artifacts. This is
an executable gate, not evidence of a live pass; representative corpus review,
model-specific prompt-injection evaluation and the E6 notebook gate remain
separate requirements.

The E5 retrieval driver accepts `ca_file`, `client_cert_file` and
`client_key_file` for the workbench mTLS endpoint. Certificate and key must be
specified together. The source revocation adapter has a separate optional
`source_tls` object with these keys; the retrieval client certificate is never
sent to the adapter implicitly. Both clients disable redirects, reject URL
credentials/query strings, verify CA/hostname and reread token files per call.

### Export the approval request after scanning

After GitOps has applied the MLflow candidate and the acquisition controller has
marked its current generation Ready, export that persisted Model and produce a
reviewable AEP request:

```sh
kubectl -n tenant-bank-nonprod get model credit-v3 -o json > scanned-model.json
workbench-model --mode=approval --scanned-model=scanned-model.json \
  --organization=bank --tier=nonprod \
  --justification='Evaluation and signature reviewed' > model-approve.json
```

The command rejects stale/unready scans, an organization/tier mismatch, missing
persisted identity, missing justification and attempts to override the model
identity with candidate flags. It copies the scanner's digest, never the MLflow
OCI tag's claimed digest. It emits a request payload only: submit it through the
organization's authenticated AEP change workflow. The file is an untrusted
snapshot; AEP must re-read the live Model, revalidate the digest and enforce
separate requester/approver identities. The command neither creates a
ModelApproval nor deploys or promotes a model. This offline CLI test is not the
J4 stand approval/migration/restore acceptance test.

The isolated parsing stage is described in [Document parsing](workbench-parser.md).
It has a real Docling worker, AppCluster sandbox runner, strict result/ACL boundary
and separate preparation/run manifests. Source adapters and durable queue wiring
remain unfinished; this stage does not make AIKnowledgeBase ingestion Ready.

### Durable RAG audit

Provider configuration requires `auditURL` (public HTTPS AEP forwarder),
`auditTokenSecret` and `auditStorageClass` (organization-encrypted storage).
Add the audit ingress address/443 to explicit egress; there is no management
pod-network dependency. Trust roots use `SSL_CERT_FILE`. The initializer receives
neither audit credentials nor a spool. Rotate the Secret and roll both replicas
to load a new token; the mounted token is read at process startup.

Before model/index work, RAG durably appends `knowledge.search.requested` or
`knowledge.answer.requested`. Before generation it persists `.retrieved` for every model-input chunk, including
inputs of failed or rejected answers. Before content release it appends one `.source`
event per chunk ID and a `.release` authorization event. Authenticated failures
with a resolved knowledge base append `.denied` and a fixed reason code. Events
contain verified actor/organization, knowledge-base identity, chunk IDs, server
request UUID and decision only. They contain no prompts, source/answer text,
tokens, group memberships or client request IDs. A release event records an
authorization decision, not proof that the client received a response. Failure
of any append returns 503 without content; there is no stdout-only fallback.
ACL expiry, request deadline and current configuration are checked after writes.

Each stable replica ordinal has its own retained 1-GiB RWO PVC. The shared client
fsyncs records and directory entries, bounds the spool to 64 MiB, retries with
1–60 second backoff, and deletes a record only after a 2xx acknowledgement.
A restarted ordinal resumes its spool; receiver deduplication uses stable event
IDs. A full disk/spool denies new requests. Older unaudited Deployments are
removed before the StatefulSet starts. Existing spool ownership/storage-class
mismatches block attachment. Storage class changes require an explicit migration.

Suspension, provider withdrawal and deletion retain spools. While pods are stopped
there is no delivery: restore the same UID runtime or mount each retained PVC
in an authorized recovery pod with the same pinned workbench image and UID 65532.
Run `/workbench-api --audit-replay --audit-dir=/var/lib/workbench/audit
--audit-url=https://audit.example/cozyai --audit-token-file=/etc/workbench/audit/token`
(with arguments on one command line). Mount exactly one retained replica PVC at
`/var/lib/workbench`, its organization token read-only, and the CA bundle using
`SSL_CERT_FILE`; permit only the approved audit ingress/DNS egress. Repeat for the
other replica PVC. Recovery opens no server listener and requires neither Qdrant
nor OIDC credentials. It has a five-minute deadline and prints only
`{"drained":true}` on success. Receiver errors return nonzero and retain records;
retry the command. A missing directory is an error, not successful empty recovery.
The runtime and recovery command take the same exclusive filesystem lock, so
recovery refuses a live writer even when RWO permits both pods on one node.
Do not delete retained volumes until the receiver confirms ingestion and the
organization retention policy permits it. Live disk-loss/restart/recovery,
WORM/SIEM delivery and encryption/key-erasure drills remain acceptance gates;
unit tests do not establish those infrastructure properties.

Durable source scheduling primitives and their current integration limits are described in [workbench-ingestion.md](workbench-ingestion.md).

For the two-phase read-only MLflow/Model/AEP stand evidence check, see
[MLflow acceptance](workbench-mlflow-acceptance.md).

For E6, run `python3 tests/e2e/workbench_notebook.py --model workbench-e2e-model`
**inside each of two disposable running notebook servers**, with the mounted helper
and an already approved public test model. Tenant names must begin
`tenant-workbench-e2e-`; configure access-token lifetime so 30–840 seconds remain.
The driver calls the gateway, waits beyond that token's expiry, then calls again
without restarting or logging in. It requires changed credentials for the same
subject/tenant, positive usage and 100 distinct request IDs within 900 seconds
(one before expiry, 99 after renewal). `--calls 2` is a smaller diagnostic only.
Output contains a subject hash, request IDs and usage, never tokens or model output.
Compare both users' request IDs and counts using the [meter evidence driver](workbench-notebook-meter.md);
renewal success is not evidence that accounting persisted. Fake-driver tests cover
stale/foreign tokens, missing usage and duplicate request IDs. Live E6 remains not run.
`UserEgress` must allow HTTPS to the public notebook ingress and gateway.

### File upload into durable ingestion

`workbench-upload` writes PDF, DOCX, HTML or Markdown (1 byte–16 MiB) to a
provider-approved `upload` source backed by the organization's S3 bucket. Declare
`kind: upload` and `uri: s3://<bucket>/<prefix>/` in AIKnowledgeBase; the provider's
IngestionRuntime source must match the kind, bucket, prefix and credential Secret
exactly. The worker uses the same durable discovery, isolated parser, gateway
embeddings and authoritative group-read checks as S3 sources. Uploader metadata
never grants access. The upload receipt does not assert parsing/indexing success.

The operator provisions versioning, tenant SSE-KMS with OpenBao, source audit and
bucket policy before enabling uploads. Users receive their own short-lived source
credentials permitting only `GetBucketVersioning` and `PutObject` to the landing
prefix with the required KMS key. Do not distribute the ingestion reader/group
probe credentials. Bucket policy must deny unencrypted writes and changes to
versioning, encryption, retention or permissions by uploaders. Administrative
source changes follow GitOps; this command only writes document data.

Provide a private (0600) JSON configuration:

```json
{"endpoint":"https://s3.example","region":"region","bucket":"organization","prefix":"uploads/","kmsKey":"organization-key"}
```

The separate private credentials file contains `AccessKey`, `SecretKey` and,
for temporary credentials, `SessionToken`. Never pass credentials on the command
line. TLS uses the system trust store (or Go's `SSL_CERT_FILE` for a corporate CA);
proxying, insecure TLS and cross-origin redirects are unavailable.

```sh
workbench-upload --config upload.json --credentials source-session.json --file policy.pdf
```

The command checks versioning, requests SSE-KMS, requires an encrypted response
and non-null version ID, and prints only an opaque object key, version and SHA256.
Original filenames are not stored as object metadata. There is a 60-second overall
network deadline and at most one PUT reaches the transport; retries and redirects
cannot replay an uncertain write. On failure the object may have committed: inspect
source audit before another upload; the command never compensates by deleting data.
No parsing occurs in the uploader. Unsupported/empty/oversized files are rejected
before network access. Normal source synchronization discovers successful uploads;
Ready still requires fresh source inventory and drained durable work.

Stand acceptance: upload a public fixture through this command using an actual
short-lived source credential, retain its version receipt privately, wait for
AIKnowledgeBase Ready, then run the existing E5 revocation driver with an allowed
and a denied user. Revoke the allowed group's source read access and verify zero
chunks after at most 900 seconds. A successful upload alone does not pass E5/S3.
Live upload/ingestion/KMS acceptance is not replaced by the TLS fixture tests.

For read-only comparison of restored MLflow tracking/registry data and artifact
bytes, use the [recovery evidence procedure](workbench-mlflow-recovery.md).
It is separate from the model-approval driver and from the complete K18 recovery drill.

MLflow migration diagnostics are content-free: the wrapper discards child-process
output and never prints exceptions containing the backend URI. Lock acquisition
and upgrade alarms are 180 seconds, the parent timeout is 370 seconds, and the
outer process deadline is 380 seconds;
Postgres connect timeout is 10 seconds and the lock query has a 10-second server
statement timeout. A migration failure keeps init incomplete; inspect the
approved database operational evidence rather than enabling URI-bearing tracebacks.
