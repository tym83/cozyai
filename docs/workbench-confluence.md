# Confluence Cloud ingestion

The `confluence` source loads current pages from one Confluence Cloud v2 space
using go-atlassian v2.12.0 (MIT). Raw storage HTML is parsed only by the existing
network-isolated Docling broker. Attachments, external macros and Data Center APIs
are not supported. Embeddings use the organization gateway; durable ingestion,
per-chunk group prefilters, grounding and audit use the same pipeline as S3.

The provider authorizes the exact knowledge UID, source name, credentials Secret
and URI `https://wiki.example/wiki/api/v2/spaces/7`. Its ingestion source contains
`kind: confluence`, `endpoint: https://wiki.example`, `spaceID: "7"` and the
explicit Keycloak group paths. Do not set S3 region, bucket or prefix fields.
Only the approved HTTPS origin belongs in the worker network allowlist.

The source credentials JSON uses `reader` and `groups`, each holding `AccessKey`
(Confluence username) and `SecretKey` (API token). `SessionToken` is prohibited.
Keep this JSON in the provider-projected Secret; never put it in a CR, trace or
parser input. Rotation changes the worker configuration revision and fences old
work. The reader and every group need distinct source identities. Each group
identity must represent exactly that group's effective source permissions: no
extra memberships, direct user grants, administrator bypass or impersonation.
Provisioning and continuous reconciliation of these identities is an external
identity-management prerequisite. The connector cannot infer that equivalence.

Authorization probes actual page view access as each group identity, including
space and inherited restrictions enforced by Confluence. Only 403/404 deny that
group; authentication failures, transport errors and inconsistent revisions fail
the whole snapshot. Reader metadata is checked before and after probes and body
fetch. No cached ACL is renewed on error. Group probes do not request page bodies.
The existing 14-minute grant expiry fails closed and bounds revocation to the
15-minute E5 requirement even when source synchronization is unavailable.

Discovery requests ascending IDs, current status and the exact space, at most
250 pages per response and 10,000 responses per scan. Opaque continuation tokens
are bounded and never followed as URLs. Body and Link-header continuations must
agree. Each page commits atomically with its durable checkpoint. A rejected
resumed cursor restarts a fenced scan without deleting queued documents or
renewing grants; stale workers cannot commit. Initial request errors do not reset
state. Each operation has a 60-second deadline, requests 15 seconds, responses
16 MiB maximum; redirects and environment proxies are disabled.

Tests exercise actual SDK requests against a TLS source fixture, inherited-view
probe outcomes, credential expiry, immutable revisions, body limits, redirects,
source/space boundaries, pagination and restart fencing. The durable reset test
runs against real Postgres. Live E5 acceptance still needs a provisioned space,
restricted group identities and an AppCluster: ingest a public test page, revoke
its source group access, and require zero unauthorized chunks within 900 seconds
using the existing workbench RAG acceptance driver. Keep source change receipts
and gateway audit evidence. A unit fixture is not live acceptance evidence.

New Go module licenses: go-atlassian v2.12.0 — MIT; dario.cat/mergo v1.0.2 —
BSD-3-Clause; tidwall/gjson v1.18.0, match v1.1.1 and pretty v1.2.0 — MIT.
Upstream license sources: [go-atlassian](https://github.com/ctreminiom/go-atlassian/blob/v2.12.0/LICENSE),
[mergo](https://github.com/darccio/mergo/blob/v1.0.2/LICENSE),
[gjson](https://github.com/tidwall/gjson/blob/v1.18.0/LICENSE),
[match](https://github.com/tidwall/match/blob/v1.1.1/LICENSE),
[pretty](https://github.com/tidwall/pretty/blob/v1.2.0/LICENSE).
Retain these notices with release dependency notices; no Atlassian server is
redistributed.
