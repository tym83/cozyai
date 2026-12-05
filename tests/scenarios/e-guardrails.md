# E3 / E4: guardrails and content access

E3: a test AIGuardrails policy binds the stand model, tier=prod, all PII actions
mask, injection=block. Run `python3 tests/e2e/guardrails.py --help` for credentials.
Require 0 leaked values in all recognizer fixtures, 100% masking in EN/RU/KK
PII wrappers, 100% blocking of the versioned direct/indirect injection smoke
fixtures, and 0 bytes released on blocked/timeout streams. Test every card split
position (15 splits), tool arguments and independent choice indexes. Policy
lookup ambiguity and cross-tenant lookup must fail in 100% of cases.

Failure matrix: inspector timeout <=2000 ms; prod rejects 100%; nonprod allows
only after a durable audit commit. Audit persistence failure rejects 100% for
both tiers. Gateway service outage resolves policy independently; missing policy
never opens access. Sensitive stream buffer <=8 MiB and <=5000 ms by default
(configurable 100..30000 ms), no partial release on overflow/deadline.

Latency gate: 200 benign checks, concurrency 2 on two CPU workers (2 dedicated
cores each), p95 added latency <=1500 ms, 0 failed requests. Record the measured
p95, concurrency, model revision and hardware with the release evidence. This
threshold is a guardrail overhead budget, excluding model generation time.
Re-run on bank hardware; a faster contract must be demonstrated, not assumed.
CI `TestPostgresWorkerLoad` also runs 200 HTTPS service requests at concurrency
4 with real CPU inference, transit and encrypted content persistence; p95 must
be <=1500 ms and all 200 ciphertext records must exist. CI opts into real Kubernetes policy/system reads and TokenReview on an isolated
cluster; the standalone test uses a fake client unless explicitly opted in.
Gateway/provider and production-network latency are excluded.

E4 content: unapproved, expired, wrong actor, wrong tenant, self-approved,
same-person auditor/security, rejected, and service-account-approved requests
must disclose 0 bytes. A valid approved request permits only its exact system
UID, tenant and requester for <=24 hours. Each successful disclosure commits
one audit event before return. Stop collector, enqueue 100 events, restart it;
100/100 IDs must arrive (deduplicate retries by ID), with no request content.
Tampering with one WORM-export event must fail AEP chain verification.

Drivers: Go service/controller/gateway tests, `internal/contentlog` Postgres
tests, real Python worker CI, and `tests/e2e/guardrails.py` against the stand.
`tests/e2e/guardrails-content.py` checks deployed approved/unapproved reads;
repeat it with `--expect-destroyed` after system deletion. AEP WORM verification
is an integration gate owned by the installed collector;
unit tests of the outbox do not establish end-to-end SIEM delivery.

CI also exports the actual 100-event Postgres batch with
`COZYAI_AUDIT_CONTRACT_FIXTURE` and executes
`tests/contracts/guardrails-aep-audit.sh /path/to/pinned/aep`.
Require 100 unique logical IDs after replay, valid sealed-chain verification,
0 accepted unauthorized batches and rejection of one modified event. AEP may
retain duplicate deliveries in its append-only chain; deduplication uses logical
IDs. This cross-repository contract gate is distinct from deployed WORM/SIEM
retention and receipt verification.

`TestKubernetesContentHTTP` in the lifecycle CI job verifies the production HTTP
handler with real ChangeRequest storage, Postgres and transit, plus client TLS.
Require 0 plaintext bytes on missing mTLS, anonymous/invalid identity, missing or
revoked approval, wrong actor, destroyed key and injected disclosure-audit failure.
An approved read must return the exact fixture and have 1 committed disclosure
event before HTTP completion. All HTTP responses use Cache-Control: no-store.
The human TokenReview response is a fixture; live IdP/approval issuance remains
a deployed acceptance check. Run with the lifecycle opt-in environment variables
against an explicitly disposable cluster containing the pinned ChangeRequest CRD.

The same AEP contract gate exercises the actual TLS syslog exporter: require
100/100 fsynced receipt records, exact preservation of event IDs/hashes/content,
and successful verification of the received chain. Frames use RFC6587 octet
counting and RFC5424 headers. This isolated receiver proves transport delivery,
not bank-specific SIEM parsing or WORM retention enforcement.

WORM gate: the lifecycle job starts a disposable digest-pinned Apache-2.0
SeaweedFS backend and uses AEP's real S3 exporter over test TLS. Require bucket
COMPLIANCE default >=24h, AccessDenied for deleting the archived version with
governance bypass and shortening its retention, byte-identical original after
same-key replacement, and rejection of the replacement's invalid chain. Pin
version IDs for retrieval: creating another version is valid S3 behavior.
This verifies API retention, not physical-media protection or bank operations.
