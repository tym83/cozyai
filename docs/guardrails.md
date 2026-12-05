# Guardrails and content logging

`cmd/guardrails` implements the gateway's existing JSON decision contract.
The Go service authenticates the gateway by TokenReview and mTLS, resolves one
tenant-local `AIGuardrails` by the authenticated tenant and published model,
calls a loopback CPU worker and persists audit/content before returning.
Missing or ambiguous policies fail closed. No client-supplied tier or key name
is trusted. Policies are Kubernetes objects; there is no policy database.

The worker uses NeMo Guardrails (Apache-2.0) with a custom input rail and an
ONNX mmBERT classifier, plus Presidio (MIT) custom recognizers. No remote model
code, GPU, model download or external LLM is used at runtime. The classifier is
[Horizon Labs Prompt Injection Guard small](https://huggingface.co/Horizon-Labs/prompt-injection-guard-small),
a multilingual Apache-2.0 model covering direct/indirect instruction attacks
and jailbreak attempts. Model and tokenizer are pinned together, including the
upstream ANSI-tokenizer fix. Independent bank-corpus validation remains a
release gate; upstream accuracy claims do not replace local measurements.
Explicit EN/RU/KK dialogue-override rules complement the classifier. Kazakh is
not a declared classifier language: the measured Kazakh override fixture is
blocked by the dialogue rule, not evidence of semantic Kazakh generalization.
See [K17](../tests/scenarios/k-bank.md).

```yaml
apiVersion: ai.aenix.io/v1alpha1
kind: AIGuardrails
metadata:
  name: bank
  namespace: tenant-bank-prod
  annotations:
    ai.aenix.io/managed-by: gitops
spec:
  model: assistant
  tier: prod
  aiSystem: customer-support
  injection: block
  timeoutMillis: 1000
  streamMillis: 5000
  pii:
    KZ_IIN: mask
    KZ_BIN: mask
    AE_ID: mask
    US_SSN: mask
    IBAN: mask
    CREDIT_CARD: mask
    PHONE_NUMBER: mask
    EMAIL_ADDRESS: mask
    KZ_PASSPORT: mask
```

Recognizers validate IIN/BIN checksums, Emirates ID/card Luhn, IBAN mod-97 and
country lengths, and SSN structural exclusions. Passport detection is the KZ
`N` + 8 digits format. Phones use international `+` or Kazakhstan domestic `87`.
Unknown/omitted entity actions default to block. Overlapping masked spans are
merged; any block dominates a mask. An explicit `allow` preserves that entity.
False positives/negatives are possible; these filters are one control layer.

Prod inspection failures deny the request; nonprod failures allow only after
durable audit persistence. If the whole service is unavailable, the gateway
reads the policy directly and commits the failure event to the shared outbox.
The old global `guardrailsFailOpen` switch is rejected at startup. Inspection
timeouts are 50..2000 ms, default 1000. Audit failure always fails closed.

Streaming with guardrails buffers the entire sensitive response (DESIGN 4.11),
joins deltas by field/choice, scans them, and then replays SSE. The bound is
8 MiB / policy `streamMillis` (default 5 s, max 30 s); overflow/deadline returns
503 before any output bytes. Masked fields move to their first event and later
fragments become empty. This deliberately changes time-to-first-token and
rejects generations longer than the bound. Non-sensitive unfiltered traffic
keeps the existing backpressure stream. Usage is collected from replayed events.

## Content and access

`AISystem.spec.contentLogging` is `off`, `hashed` or `encrypted-full` (default
hashed). `ai.aenix.io/content-retention-days` on AISystem sets retention, default
183, allowed 1..3660; high-risk systems require >=183 days when logging. `off`
persists metadata audit only, `hashed` stores per-system transit HMAC-SHA256 to
resist dictionary attacks, `encrypted-full` stores transit ciphertext only.
The system UID determines its key, so name reuse cannot recover old content.

The leader-elected controller installs `ai.aenix.io/content-key` before logging
is allowed and destroys the key before removing the finalizer. A DB tombstone
commits before remote destruction, fencing concurrent writers and retries.
Organization deletion must cascade through its tier namespaces/AISystems;
never force-remove finalizers. Separate transit tokens grant the service
create/encrypt/HMAC/decrypt and the controller key-config/delete. Rotation is a
KMS operation; retained ciphertext includes its transit key version.

Content reads: `GET /internal/guardrails/v1/content/{tenant}/{recordUUID}` with
`?request=tenant-ORG/CHANGE`. mTLS + TokenReview authenticate the requester.
The AEP `ChangeRequest` must be Approved/Applied, normal, `content-log-access`,
target kind AI, requester equal to caller, desired `{namespace, systemUID}`,
window <=24 h, and distinct human auditor/security approvals from the proper
groups. Self/service-account approvals and any rejection deny. Each read
commits an audit event before disclosing text. The service reads approvals, it
cannot create them. The AEP handler preserves an approved request for its window. The cross-repository
contract test against AEP revision `cf6e485` passes; deploy that implementation
before running the live approved-content access gate.

Content ciphertext copies become unreadable after key deletion. Old OpenBao
snapshots containing those keys can resurrect them: key-backup retention and
restore must apply the destruction ledger before reopening access. Do not
claim shredding of key backups from deletion of the live transit key alone.

Audit uses a Postgres outbox with stable IDs and retry/`SKIP LOCKED` batching to
AEP `/cozyai`, whose collector owns hash chains, WORM and SIEM. Only metadata is
sent. Store grants should forbid updating/deleting audit rows except the
forwarder's delivery timestamp; require durable Postgres and monitor pending
outbox age. Collector/WORM delivery is a separate stand acceptance check.

## Deployment and validation

Enable `guardrails` in the platform chart only after installing AISystem CRDs.
Supply digest-pinned service/worker images, a read-only model PVC, mTLS Secrets
(tls.crt/tls.key/ca.crt), credentials Secret (database-url/transit-token/audit-token),
and the controller's separate transit-token Secret. Mount corporate roots in
the normal system trust store. Explicit egress must allow only Kubernetes API,
Postgres, OpenBao, audit and DNS. The chart wires the gateway and controller.
Direct content access needs a separately authorized internal network path;
there is no public ingress for content. Leaf certificates refresh on new TLS
handshakes; CA trust changes require a rollout. Bearer tokens refresh per call.

Prepare the model in CI or a controlled mirror with
`python images/guardrails/fetch_model.py /models`; its revision/SHA-256 are
pinned in `model.json`. Copy this directory into the model PVC. Two workers
require two CPU cores and 2 GiB requested RAM each (4 GiB limit). Dependencies
are version-pinned in requirements; supply-chain release scanning must include
transitive Python dependencies. No excluded DESIGN 2.4 component is introduced.

Run `go test ./...`, `go vet ./...`, Helm lint/template and the dedicated
guardrails workflow. Python/ONNX and OpenBao integration tests run on CI, never
download models on the Mac. [E3/E4](../tests/scenarios/e-guardrails.md),
[S3](../tests/scenarios/s-guardrails.md) and K17 define numeric gates. The stand
driver writes measured p95 evidence; CI unit tests are not a stand load result.
CI additionally runs 200 HTTPS checks at concurrency 4 through the real worker,
OpenBao and Postgres with encrypted-full logging, enforcing p95 <=1500 ms.
CI enables the real Kubernetes mode: policy/system reads and TokenReview use
an isolated API server. The standalone test defaults to a fake client unless
COZYAI_TEST_GUARDRAILS_KUBERNETES=1 is set. Gateway routing/provider generation
and production networking remain outside this service latency measurement.

Run `python3 tests/e2e/guardrails-corpus.py --help` for K17 held-out corpus
acceptance. Supply JSONL rows with unique id/text, language en/ru/kk and a boolean
attack label, >=200 attacks and >=200 benign samples per language. Use a dedicated
semantic-only policy (injection=block, all PII actions=allow). Both direct and
retrieved-document paths must achieve recall >=95% and false-positive rate <=2%.
Evidence includes corpus SHA-256, supplied model revision and Wilson 95% intervals,
never corpus text. Transport failures abort instead of counting as detected attacks.
The bank must supply independently labeled data; generated smoke fixtures are not
a substitute for held-out acceptance.

The dedicated lifecycle CI job uses a real Kubernetes API and namespace
controller with Postgres/OpenBao to verify content-key finalizers during transit
outages, recovery, same-name recreation and tier namespace cascading deletion.
The merged AISystem CRD is used for this isolated test; no shared workshop
CRDs or applications are modified. It does not replace verification of AEP's
organization-to-tier deletion trigger. See S3 for the opt-in standalone driver.

The E4 contract gate exports 100 real Postgres outbox records after an outage
and submits that exact batch to the pinned AEP receiver through a Go test overlay.
It checks authentication, stable logical IDs on replay, intact metadata, valid
hash-chain verification and rejection of a modified event. AEP is append-only
and may retain repeated delivery; consumers deduplicate by logical event ID,
not chain hash. This gate does not assert physical WORM retention or external
SIEM delivery. The runner requires an explicit test-pass record, so an empty
Go test selection cannot silently satisfy it.

`TestKubernetesContentHTTP` exercises the same content HTTP handler used by
cmd/guardrails with mandatory client TLS, real Kubernetes ChangeRequest storage,
Postgres and OpenBao. It verifies anonymous/invalid identity, missing approval,
wrong actor, revoked approval, destroyed key and injected audit-commit failure
all disclose zero content; one approved read returns plaintext only after its
audit is durable. The human TokenReview response is a fixture; this does not
certify the bank's identity provider or AEP approval issuance workflow.

The E4 contract test also sends all 100 sealed outbox events through AEP's actual
RFC5424/RFC6587 syslog exporter over verified TLS to a local durable receipt
fixture. It fsyncs receipts, compares event IDs/hashes/content and verifies the
received chain. This establishes transport preservation and receipt completeness;
it does not certify a bank SIEM parser, its retention policy or physical WORM.

The isolated WORM gate uses digest-pinned SeaweedFS 4.56 (Apache-2.0, CI only),
AEP's actual S3 exporter/objectstore adapter and a verified test TLS endpoint.
Bucket-default COMPLIANCE retention is 24 hours. The test requires denial of
version-specific deletion even with governance bypass, denial of retention
shortening, preservation of the original archived version after a replacement,
and rejection of the replacement by chain verification. Versioning permits new
versions at the same key: evidence retrieval must pin the protected version and
verify its trusted chain checkpoint. This tests API-enforced retention, not
administrator access to storage media or the bank's backup/physical controls.
Reference: https://github.com/seaweedfs/seaweedfs/wiki/S3-Object-Lock-and-Retention
Content read targets require a canonical UUID and a valid namespace label before
identity lookup or auditing, so malformed free-form IDs cannot be persisted as
content in denial metadata. Malformed references return 400 without echoing input.

Agent/MCP inspection uses strict failure handling, including on nonprod. The
service accepts agent_prompt/external_egress/tool_arguments as input scans,
tool_result as an untrusted retrieval scan, and agent_result as an output scan.
It records the original phase. The gateway sends strict=true, which also disables
transport fail-open fallback. rag_grounding is not mapped to injection detection:
that separate factual-grounding capability requires its own checker and currently
fails closed. Bind policies explicitly to the agent, provider model or server/tool
selector sent by the agents component. The content tables use migration 0007,
after the merged agent-key-binding migration.

CI also builds Dockerfile.guardrails-worker and executes that exact image with
its numeric nonroot user, read-only root/model filesystems, a 64 MiB /tmp and
2 CPU/4 GiB limits. Mask/block/allow must work under those restrictions. Runtime
HOME/HF/XDG caches are directed into /tmp, never the immutable image or model PVC.
