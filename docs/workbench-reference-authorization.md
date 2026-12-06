# Authorization of saved source references

The organization retrieval service exposes `POST /v1/references/authorize`.
Send a freshly verified user's bearer token over the existing mTLS boundary and
1–100 references for this knowledge base:

```json
{"references":[{"id":"chunk-id","document":"source-document-id","sha256":"<64 lowercase hex characters>"}]}
```

The digest binds the exact UTF-8 indexed chunk text. The endpoint returns **204
with no body** only after all references pass. It reads current payloads using
Qdrant `consistency=all`, the mandatory tenant/knowledge/group/freshness prefilter,
and verifies document identity and content digest. It checks ACLs again after
receiving the response. Removed chunks, duplicate IDs, changed text/document,
revoked groups, ACLs aged 14 minutes or more, future ACL timestamps, expired
identity and index failures cannot authorize access. The request deadline is
30 seconds. No source text, digests or tokens enter audit events or responses.
Requests and decisions are persisted to the existing durable audit outbox;
audit failure denies access. A second index check after audit persistence prevents
that delay from extending an earlier authorization. Runtime configuration must
still match before the response. Responses have `Cache-Control: no-store` and
carry no reusable grant or cache lifetime.

A history/trace reader must take **all** generation-input references, including
uncited inputs, from its trusted stored provenance. Never accept the user's
selection of references as proof that an entire answer is accessible. For multiple
knowledge bases, every applicable authorization must pass immediately before
release; any failure hides the complete dependent answer. Protect provenance and
digests with the same access and retention policy as the saved record. This
endpoint does not establish record ownership, authenticate a saved reference set,
permit content persistence, or grant `content-log-access`/decryption. Those remain
separate mandatory checks; a successful response is a point-in-time source-access
check, not an atomic authorization of a later independent read.

HTTP 401 rejects missing credentials, 403 rejects identity/source access, 400
rejects malformed requests, and 503 rejects configuration/audit/index availability. Transport failures cannot count
as source revocation. Neither denial nor unavailability permits cached history. Clients must not log request bodies.

This is an implemented integration boundary with TLS HTTP tests, not completed
LibreChat/Langfuse history integration. Those readers, complete stored provenance,
content policy enforcement and live AppCluster acceptance remain outstanding.

For the live E5 driver, add `references_url` (the HTTPS endpoint above) to the
existing `tests/e2e/workbench.py --config ...` fixture. It captures and hashes
initial authorized chunks for both the revoked and independent control document,
verifies both positive baselines and the denied user's negative baseline, then
changes the authoritative source via the existing fixture adapter. It requires
two consecutive successful control checks plus target denial and target removal
from retrieval within 900 seconds, including adapter/request time. Only 403
counts as source denial; 401/429/5xx/transport failures abort. The receipt reports
`saved_reference_authorization=passed`, while `history_and_traces=not_tested`
remains explicit: the driver does not exercise a history UI or stored messages.

To capture complete provenance at generation time, send
`{"query":"...","include_references":true}` to `/v1/answer`. After the same
grounding, audit and source-authorization gates, the response includes
`knowledge_base` and `references` alongside `answer`/`citations`. References cover
**all** model inputs, including uncited chunks, and are constructed by the server
from the exact checked text; the model cannot supply them. Without the flag the
existing answer response stays unchanged. A trusted chat/trace backend must store
this server response under the applicable content policy; accepting browser-edited
provenance would defeat the protection. No persistence is added to the RAG service.
