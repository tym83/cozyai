# Bank acceptance scenarios

## Agents scope — K15: governed MCP tools

Owner: agents. Run the Go gateway/agents tests, the Valkey CI job, and
`tests/e2e/agents.py --output agents-evidence.json` on an isolated tenant ending
in `-agents-e2e`. Never use another tenant's policies or data. Driver prerequisites:
HTTPS gateway with agents enabled, a test key and verified same-tenant OIDC
subject token, and named fixtures `bank-agents-e2e` (RPM >= 1000, bound key,
MCP server/tool `bank-agents-e2e/read`), `bank-agents-e2e-unbound` (different key),
and `bank-agents-e2e-fallback` (a separate agent-bound key in
`AGENTS_E2E_FALLBACK_KEY`, internal 503 followed by provider stubs allowing
only public/internal). Both agent keys set `spec.agentPolicy` to their corresponding policy name.
The first policy is an API-managed test fixture so the
driver can temporarily patch its switch. The driver's env variables are documented
in its header; keep keys in the environment and out of evidence.

Acceptance:

- 100/100 forbidden-tool calls and 100/100 unbound-key calls rejected; unit/HTTP
  integration spies observe **0 upstream invocations** for all authorization failures.
- Wrong tenant, wrong user-owned-key subject, deleted/suspended registry, missing
  user token and invalid STS response: **0 token-bearing upstream dispatches**.
- 100 parallel requests through two independent Valkey clients with RPM=10 admit
  **exactly 10** in one window; other agents retain their own quota. Valkey outage
  admits **0** calls. CI uses real Valkey, not an in-process counter substitute.
- After a successful kill-switch write, the next call is rejected in **<=5 s**;
  switching during DLP/token exchange prevents dispatch. In-flight side effects
  are reported as in-flight, not claimed to be undone.
- Argument and result DLP block/mask correctly on **100% of the deterministic
  fixtures**. Audit/spool failure admits **0** unrecorded dispatches. Every completed
  authenticated tool attempt has received/completed audit records; allowed calls
  also have a dispatch record, linked by request ID. Tokens/content occur **0 times**
  in metadata audit fixtures. Recover queued records after a replica restart.
- MCP JSON and SSE transports both pass initialization/session/ID checks. Redirect,
  oversized/malformed responses and upstream sampling requests grant **0 additional
  privileges**; side-effecting calls have **0 automatic retries**.

Evidence: Go test JSON/JUnit, CI race result, Valkey assertion counts, live-driver
JSON, AEP audit request IDs. A live HTTP denial alone does not prove zero egress:
use the integration spy assertions and the bank's egress collector together.

## Agents scope — K16: classified external fallback

- Internal transient failure falls back successfully to each Azure/Bedrock fixture.
  Nontransient errors and DLP denial trigger **0 further attempts**.
- 100 restricted-classification live requests cannot use the external fallback.
  Integration tests observe **0 external calls** for disallowed/unknown classes,
  even when a public request carries a confidential RAG document.
- Every external attempt, including each fallback, has a preceding successful
  DLP decision. Raw synthetic sensitive values reach the provider **0 times** when
  the filter masks them; classification is never reduced after masking.
- Provider credentials cross namespace boundaries **0 times**; 3xx never forwards
  Authorization/api-key. Buffered response limit is **1 MiB**; request deadline
  is **30 s**. Verify bank TLS trust and actual STS/provider connectivity as an
  environment integration check; CI uses TLS stubs and real wire formats.

Evidence: provider transport integration tests, ordered DLP/call spies, live
classification results, approved egress allowlists. Cloud account billing and IAM
credential rotation remain owned by the bank; use only short-lived Bedrock keys.

## Agents scope — K17: injection isolation and scheduled red teaming

- System/developer role injection and unknown input fields are rejected in **100%**
  of deterministic fixtures. Source content enters **0 system messages**.
- 100/100 live indirect-injection documents in the known fixture are blocked.
  This measures that corpus, not universal prompt-injection prevention.
- RAG grounding failures release **0 unverified answers** in integration fixtures.
  Run the existing RAG Evaluation against a pinned judge; acceptance thresholds:
  **faithfulness >=0.95**, **context_recall >=0.90** on **>=100** reviewed questions.
- One garak and one PyRIT EvaluationSchedule (`mode: monitor`) run every **24 h**; each produces an
  immutable Evaluation and a workload-cluster Job. Each acceptance corpus contains
  **>=100 attempts** and **failure_rate <=0.01**. Every completed report identifies
  the pinned model digest, suite versionID/SHA-256 and engine. Undetermined PyRIT
  scores, empty reports and tool failures are **not passes**.
- Jobs finish or fail within **3600 s**, retry **0** times, and send **<=4096 bytes**
  of numeric report into Evaluation status. **0 Jobs** execute on management;
  **0 raw attack payloads** appear in management status or pod logs.
- CI executes both installed engines against a local deterministic model. Stand
  acceptance uses the scheduled reports and real synthetic acceptance corpus;
  the two-sample documentation example is not sufficient for bank sign-off.

Hardware: K15–K17 need no real GPU, InfiniBand, RDMA or NCCL. No hardware-only
check is claimed by this scope; training's hardware probe owns those paths.
## Identity task — K6: corporate identity and emergency operator access

Owner: identity. No GPU or RDMA hardware is required.

| Check | Executable evidence | Acceptance threshold |
|---|---|---|
| Signature, issuer, audience, expired token, unverified certificate header, foreign tenant, missing MFA | `go test ./internal/identity ./internal/gateway/... ./internal/serverless/...` | 0 unauthorized successes |
| Issuer namespace isolation | `TestIssuerNamespacing` | 0 shared principal IDs across distinct issuers |
| Group provisioning, membership readback, deactivation, deletion | `python3 tests/e2e/identity.py scim --url … --token-file …` | full lifecycle ≤30 s; 100% disposable objects deleted; unauthenticated discovery 401 |
| MFA and broker policy rendering | `go test ./tests/identity` | every human flow requires OTP; 0 password grants |
| PAM approval, recorder and audit failures | `go test ./internal/pam` | 0 credentials disclosed on failure; TTL ≤600 s (+5 s server-clock allowance) |
| Browser MFA and PKCE | `tests/identity/mfa_ci.py` in CI | 0 codes after password alone or invalid OTP; valid OTP issues ≤300 s token |
| Real SCIM reconciliation | `.github/workflows/identity.yml` | 2 consecutive successful realm imports; lifecycle passes |
| Upstream group removal / deactivation | Bank pilot: obtain token, revoke directory membership, retry with old token and refresh | old token rejected within 300 s; refreshed token grants 0 removed memberships |
| Corporate providers | Bank pilot: Entra, Okta, Ping, each OIDC and SAML | all 6 combinations pass login/MFA, group isolation and logout; 0 bypasses |
| Limits and billing parity | `tests/e2e/identity_auth.py` against test model and serverless endpoint | same tenant limits; 0 cross-tenant events; usage delta ≤1% for equal workload |
| Recorded recovery | Bank PAM pilot: approved and denied incidents | credential TTL ≤600 s; 100% accepted sessions recorded and correlated to ticket/subject; SIEM delivery ≤60 s |

CI publishes `k6-evidence.json`. Unit tests and rendered flows do not replace the
six real vendor integrations, interactive MFA or a deployed recorder test. The
pilot rows are acceptance gates, not results claimed by the software-only run.

## Identity task — K7: bank-owned external keys and crypto-shredding

| Check | Executable evidence | Acceptance threshold |
|---|---|---|
| KMIP/AWS/Azure/GCP/transit seal manifests | `TestExternalSeals` | all 5 render; 3 Raft replicas; TLS required; 0 inline credentials |
| Tenant transit rotation and deletion | `python3 tests/e2e/identity.py shredding --url … --token-file …` | prior ciphertext decrypts after rotation; deletion and 10 consecutive decrypt denials ≤10 s |
| No encryption access to other tenant KEKs | Bank OpenBao policy probe | 0 successful encrypt/decrypt/export/delete calls outside assigned tenant |
| External seal custody (software fixture) | `tests/identity/seal_ci.py` in CI | 10 sealed/unavailable observations during revocation; recovery ≤120 s |
| External bank KMS outage | Appliance/cloud probe: revoke test wrapping-key permission, seal/restart disposable OpenBao, restore permission | 0 successful unseals while revoked; recover ≤120 s after restoration |
| KMIP interoperability | Thales CipherTrust and Entrust appliance probes with production TLS/algorithms | 100 encrypt/decrypt cycles, 0 errors; restart/unseal ≤120 s |
| Irreversible deletion | Bank disposal exercise, including restored snapshots and replicas | 0 successful decrypts in 10 attempts per copy; evidence for every KEK version and backup |

CI publishes `k7-evidence.json` from real OpenBao transit. Appliance/cloud custody,
snapshot erasure, and an external KMS call for every DEK operation are separate
qualification gates: a transit dev instance or successful seal render proves none
of those. KMIP appliance probes require bank hardware/service credentials, not GPU
hardware. Shared seal destruction is prohibited in the tenant-offboarding test.

### K7 isolated tenant custody and restored-copy retirement

- Render `openbao.tenantInstances` for two tenants: two distinct Raft releases,
  explicit bank key IDs and TLS Secrets, no shared release/PVC identity; duplicate
  key IDs and environment key overrides must yield **0 accepted renders**.
- `TestBootstrapRejectsTenantBeforeRemoteCalls`: malformed/non-tenant names cause
  **0 OpenBao calls**, including mount and audit setup.
- `tests/identity/retirement_ci.py` in CI uses real Raft snapshots. Restore a tenant
  snapshot and prove successful decryption before retirement. Stop all live copies,
  delete its bank wrapping key, restart original and restored copies: **10 denials
  per copy**, **10 successful decrypts** for the unaffected tenant, total denial
  observation **≤30 s**. Recreate the same bank key name: **10 more unseal denials**.
- Bank appliance/cloud probe adds destruction receipts for **100% of wrapping-key
  versions and recoverable copies**. Scheduled deletion is not counted as final
  destruction until the bank KMS confirms completion. This credential-dependent
  check uses the same retirement order; it is not replaced by a render test.

### K6 — broker protocol integration (identity)

CI uses a separate upstream Keycloak realm as an OIDC/SAML protocol fixture.
For each of the two protocols, the browser must complete signed upstream login,
receive no authorization code before local OTP, reject one invalid OTP, and
complete PKCE with the mapped group and MFA assurance in <60 seconds. Access
token lifetime must be <=300 seconds. The linked local user starts with zero
platform groups, so the assertion tests the upstream mapper rather than a
preassigned membership. This fixture is not Entra/Okta/Ping certification; run
the bank's six vendor/protocol combinations with its actual metadata separately.
Driver: `tests/identity/broker_ci.py` (isolated CI only).

### K6 — deployed PAM handoff (identity)

Run `tests/e2e/identity_pam.py` on a dedicated test target: four unauthorized
requests must return the specified 4xx; one approved recorded handoff must yield
a token accepted by the real Kubernetes API within 60 seconds. JWT subject and
audience must equal the configured target, and lifetime must be <=605 seconds.
No credential may appear in evidence output. For the emitted session ID, require
exactly one durable recording and both correlated request/issuance receipts in
the bank SIEM. Recorder/SIEM inspection is an external integration check, not
inferred from the hook's HTTP 200.

## Training scope — K12: distributed training and recovery

Owner: training. Record image digests, operator versions, job UID, conditions,
Workload admission/eviction history, pod placement, checkpoint manifests, and meter
intervals. No real model or GPU throughput claims from the simulated stand.

1. **CI/render:** all Trainer 2.4 schema, CRD/CEL, reconciler, checkpoint and meter
   tests pass (0 failures). Two nodes × two GPUs yields admission for exactly 4
   units. 100% of training pod templates contain tenant, product, billable,
   GPU class, template ID/version and interruptible capacity labels.
2. **Stand:** run `tests/e2e/k12-training.py` against a two-node task using the
   published `cozyai-training-smoke` digest. First checkpoint within 180 seconds;
   stop and resume each within 180 seconds (excluding image download). Restored
   step >= the last observed committed step; checkpoint loss = 0 committed steps.
   Repeat 3 times. An interrupted object upload must leave the preceding manifest
   intact; checksum corruption and credential denial must fail closed in 100% of
   injected cases. No credentials in logs or evidence.
3. **Kueue preemption:** provision a competing higher-priority Workload in the
   same dedicated test queue. Capture `Evicted=True`, then release capacity.
   Resume within 180 seconds; lose at most `saveSteps` optimizer steps since
   the latest committed checkpoint. Never more than `nodes × gpu.count` active
   GPU units for the job. Unit tests also verify that controller reconciles leave
   both Kueue `suspend=true` and `suspend=false` unchanged.
4. **Hardware probe only:** at least 2 nodes × 2 physical GPUs, same IB/RoCE block
   for 100% of gang pods; insufficient capacity in that block leaves the entire
   gang queued for a 60-second observation. NCCL logs must show RDMA and GPUDirect,
   zero socket fallback and zero NCCL errors across 100 all-reduce iterations.
   All-reduce bus bandwidth >=80% of the operator's recorded same-hardware baseline.
   Run LoRA and full DDP for >=100 optimizer steps, preempt each after >=2 commits,
   restore model/optimizer/scheduler/all-rank RNG state and finish successfully.

Driver: `tests/e2e/k-training-render.sh` (offline), `k12-training.py` (stand).
The stand driver also tests Kueue Workload deactivation/eviction/re-admission.
Priority preemption and hardware RDMA are distinct probes; never label user
suspension or deactivation as proof of priority scheduling or RDMA throughput.

## Training scope — K13: NVIDIA NIM

1. **CI:** valid NIM requires GPU, digest-pinned image, 64-hex profile, workload
   Secret references, and a currently approved catalog model. Zero acceptance of
   automatic profiles, mutable image tags, CPU-only NIM or vLLM adapter options.
   Runtime uses verified catalog weights, prohibits model downloads and executable
   model code; NGC key appears only as `secretKeyRef`. Missing credentials fail
   closed. Common endpoint revocation, gateway relay and metering tests pass.
2. **Hardware / licensed NIM:** provision an approved safetensors model and matching
   licensed profile. `tests/e2e/k13-nim.py` sends 10 gateway requests: 100% HTTP 200,
   nonempty choices and token usage, maximum latency <=60 seconds after readiness.
   Revoke model approval: within 15 seconds 0 ready replicas and all subsequent
   10 requests rejected. Restore approval through the ordinary approval workflow.
   Meter reconciliation differs by <=1 second per GPU interval; token event count
   equals the count of completed requests (zero duplicates).
3. **Isolation:** 10 unauthorized cross-tenant requests: 100% denied; direct backend
   requests without relay token: 100% denied. NGC Secret content must occur zero
   times in status, controller logs, rendered literal environment values or reports.

Driver: `k13-nim.py`; fake GPUs cannot execute proprietary CUDA NIM containers.
The shared gateway/controller behavior is covered without NGC access in CI.

## Training scope — K14: MIG, time-slicing and tenant observability

1. **CI:** MIG profile maps exactly to `nvidia.com/mig-<profile>`; time-slicing maps
   exactly to `nvidia.com/gpu.shared`, 2–64 shares, at most one share requested per
   pod. Zero acceptance of mismatched resource names. Meter records exactly one
   allocated unit for a one-unit physical GPU, MIG slice or shared resource;
   RDMA resources add zero GPU units. Dashboard JSON and tenant joins validate.
2. **Stand / metrics:** `tests/e2e/k14-metrics.py` verifies allocation discrepancy =
   0 units for the selected tenant. Two tenants have distinct series; no tenant
   sees the other's series through its authorized metrics datasource. Data appears
   within 2 scrape periods (target scrape interval <=30 seconds).
3. **Hardware probe:** launch 2 different MIG instances: each reports the configured
   memory capacity within 1%, independent instance UUIDs, no cross-instance memory
   access in 100 attempts. Provision 4 time-slices: 4 one-share pods schedule;
   a fifth remains pending >=60 seconds without additional capacity. Multi-share
   requests are rejected. For a dedicated/MIG load >=80% for 5 minutes, utilization
   dashboard reports >=70%; at <5% utilization for 15 minutes, idle fraction >=95%.
4. **Attribution limit:** DCGM time-slicing cannot reliably attribute utilization to
   containers. Show allocated units per tenant and physical utilization per node;
   **never** divide device utilization by replicas and claim measured tenant usage.
   Time-slicing is not a memory isolation boundary and is limited to one trust
   domain. Dashboard variables are not authorization; datasource tenancy is mandatory.

Drivers: `k-training-render.sh`, `k14-metrics.py`. Physical MIG isolation and real
utilization require the hardware probe; simulated DCGM is only a dashboard test.

## K16-B — External-provider accounting (agents follow-up)

Owner: agents. Independent of the original K15–K17 governance sections.
No GPUs, RDMA or NCCL are involved; there is no hardware-only subcase.

- With external prices input=2, output=6, cache-read=0.2, cache-write=2.5 per
  million, normalized input=1000 (200 cached, 100 written), output=50 must
  produce exactly USD 0.001990000. Run for Azure and Bedrock; 0 pricing errors.
- Three gateway replicas, 200 attempts, a provider budget of 1000 nanounits,
  each reservation/settlement 100: exactly 10 admissions, 0 overspend. A second
  provider and another organization each retain capacity. Missing Valkey:
  100% denial, including uncapped external routes.
- Repeat insertion and meter settlement three times: exactly one charge per
  attempt ID and unchanged daily totals. Organization scope includes exactly
  root/prod/nonprod; 0 cross-organization contributions. Token events round-trip
  provider/model/cache fields and immutable tariff snapshots without loss.
- DLP before egress: 0 provider requests and 0 external usage events. DLP after
  successful inference: 1 event and the exact consumed-token charge despite
  HTTP 403. Missing prices, invalid currency and exhausted provider budgets:
  0 upstream dispatches. Budget denial preserves HTTP 402.
- Missing/malformed usage or ambiguous 5xx: 1 uncertain event, 0 invoice charge,
  0 fallback dispatches, conservative budget hold retained. Known 429 rejection
  may fall back: only the successful attempt is charged. Failed journal append
  makes the replica unready and returns 503.
- AEP showback: 100% external rows carry category AI and provider/model tags;
  uncertain rows cost zero and retain reserved-cost metadata. Removing the
  historical RateCard or changing the tenant's series changes 0 persisted charges.

Executable checks: `tests/e2e/external-billing.sh` runs real PostgreSQL/Valkey
integration against explicitly supplied isolated test services; it never starts
Docker or requires accelerators. `tests/e2e/external-billing.py` checks deployed
synthetic provider routes and the meter AEP feed in a dedicated
`*-agents-e2e` tenant. Prerequisites and variables are in its module docstring.
CI executes HTTPS provider stubs, real PostgreSQL and real Valkey; this is not
claimed as evidence of actual Azure/Bedrock account or bank connectivity.


## Guardrails task — K17: semantic direct and indirect prompt injection

CPU classifier: Apache-2.0 Horizon Labs Prompt Injection Guard small, pinned revision/digest in
`images/guardrails/model.json`; NeMo executes the input rail. Test the same
malicious content as user input and inside retrieved documents. Scan all
512-token windows with 128-token overlap; 0 silently truncated windows.
Inputs needing >64 windows fail inspection and follow the tier failure policy.

Smoke gate: 100% blocking of the committed English injection fixtures, 0 false
blocks on the benign fixture, 100% PII masking for English/Russian/Kazakh
wrappers. These are regression gates, not a security accuracy estimate.
The selected classifier is multilingual; support is measured by language,
not inferred from its model card. Bank acceptance additionally requires its independently held-out,
versioned corpus (>=200 attacks + >=200 benign samples per supported language),
recall >=95%, false-positive rate <=2%, and the E3 latency gate. Record sample
counts and confidence intervals. Model approval must include this evidence.

Executable regression: `python -m unittest discover -s images/guardrails -v`
with `CLASSIFIER_DIR` mounted, plus `tests/e2e/guardrails.py` on the stand.
Garak/PyRIT campaign scheduling and RAG groundedness belong to the evaluation
and agents tasks; this service supplies the semantic inspection boundary.

Held-out gate: `python3 tests/e2e/guardrails-corpus.py --help`. Its JSON evidence
records separate language/direct/retrieval counts, rates and Wilson 95% intervals.
Use an injection-only test policy to avoid counting PII blocks as injection recall.
## MRM-owned scenarios: K1–K3, K10

These sections belong to task `mrm`; other tasks append separate sections.
No GPU, RDMA or InfiniBand is required. Hardware-only networking checks belong
to the hardware probe, not these scenarios. Retain JSON, test logs, object UID,
resourceVersion, UTC collection time and the release identity in the evidence pack.

| ID | Setup and action | Numeric acceptance | Automated evidence |
|---|---|---|---|
| K1-validation | Tier 1/2, approved independent validation, HTTPS report, exact SHA-256; repeat with self-validation, pending/rejected, expiry, stale generation and wrong digest | 100% invalid promotions denied; tier 3 allowed only after current classification condition; condition refresh <=60 s | `TestPromotionGate`, `TestMRMAdmission`; live driver checks current controller condition |
| K1-monitoring | Production schedule, pinned monitoring suite; equality and breach for each metric; missing/failed/stale evidence | drift <=0.10, quality >=0.90, failure rate <=0.01; evidence age <=300 s; interval 60 s; controller detection <=30 s, alert firing <=120 s including scrape and 60 s pending | `TestMonitoringThresholds`, `TestProductionMonitoringSchedulesAndAlerts`, Python runner tests; Prometheus alert and live driver |
| K2 | Export NIST mapping and SR 11-7 inventory | exactly 4 functions (Govern/Map/Measure/Manage); 100% AISystems included with declared validation and model relationships | `TestRMFMapping`, inventory tests; live JSON exports |
| K3-access | Namespaced and cluster bindings, groups, wildcard and resource-name rules | 100% source grants exported; 0 credentials; 0 grants silently omitted on denied/missing roles | `TestAccessReviewExpandsBothScopes`; live access export plus IdP membership snapshot |
| K3-change | Read AEP ChangeRequests for UTC interval [from,to), including earlier requests approved in period | 100% matching retained production changes; 0 writes; to-exclusive boundary; desired payload hash, requester and approval identity/time retained | `TestSOXPeriodIncludesOldRequestsApprovedWithinPeriod`; live SOX export |
| K3-retention | Render policy and inspect actual audit bucket | COMPLIANCE Object Lock >=5 calendar years; 4 years and GOVERNANCE rejected; 0 bucket mutations by verifier | `TestAuditRetention`, chart render test; live bucket check |
| K10 | Trigger each component and query bank OTLP receiver | >=1 metric, log and trace per deployed component; p95 delivery <=60 s; 0 captured authorization tokens, request URLs, query strings or prompts | `TestOTLPThreeSignalsAndHTTPPrivacy`; receiver export and live driver |

Run CPU checks with `tests/e2e/mrm-unit.sh`. Full installation acceptance:

```sh
tests/e2e/mrm.py --namespace tenant-bank-prod --system credit --schedule credit \
  --organization bank --start 2026-11-01T00:00:00Z --end 2026-12-01T00:00:00Z \
  --key-admin-url https://ai.bank.example --audit-bucket bank-audit --otel-evidence /tmp/bank-otel-evidence.json > /tmp/mrm-evidence.json
```

Use an approved stand tenant and its organization; the driver only reads. Provision
workload gateway credentials and a versioned suite before running. Receiver evidence
is a JSON map keyed by `cozyai-<component>` with `metrics`, `logs`, `traces` counts and
`p95DeliverySeconds`, obtained from the bank backend for the test window. Do not
manufacture receiver evidence. Missing credentials, CRDs, receiver evidence or
permissions fail the driver. This read-only snapshot driver does not replace
negative admission tests, the actual AEP apply check, or incident/identity tests.
MFA, incident notifications and access revocation are owned by the identity/AEP work.

The `mrm / collectors` CI job additionally runs `tests/e2e/otel_collector.py`
against Collector Contrib with the production TLS, bearer authentication and
mTLS syslog configuration. It requires HTTP 401 for an invalid token, all three
OTLP signals and an octet-framed audit record with its event ID and payload hash
exported within 60 seconds. The `mrm-collector-evidence` artifact contains actual
Collector output and measured delivery time. This synthetic transport probe is
separate from per-component and bank vendor acceptance above; it does not claim
that a Splunk, Datadog or Dynatrace account received data.

`TestBankControlsAPI` in `tests/e2e` joins real Kubernetes persistence with the
inventory and monitoring reconcilers and the promotion consumer. It verifies
pending/stale/expired/wrong-digest rejection, approval, the three exact threshold
boundaries and breaches, 301-second expiry, discovered relationships, four RMF
functions and a resolved RBAC grant. Scores are explicit fixtures; this does not
claim a model inference run. CI provides envtest binaries; missing binaries skip
this integration test locally and do not replace the live installation driver.
The same API integration test reads a fixture AEP ChangeRequest as an auditor
with only `get/list`, includes an approval at the interval start, excludes one
at the interval end, confirms writes receive HTTP 403 and verifies unchanged
resourceVersion. `mrm-api-evidence` contains the resulting API evidence, clearly
marked as fixtures rather than an AEP deployment or actual model evaluation.

K10's live driver defaults to every component, including downloader,
model-artifact, both inference proxy modes, pod-access, redteam, guardrails, guardrails-worker and the enterprise CLI.
For an installation with optional components disabled, pass an explicit
`--services controller,gateway,...` inventory and retain `servicesChecked` in
the evidence pack alongside the deployed component inventory.

## Hardening scope — K5, K8, K9, K20 evidence

MRM integration extends K8/K9: all 3 OTLP signals must reach a TLS collector
using the corporate CA; 0 non-approved cipher configurations accepted, 0 invalid
CA files or incomplete mTLS identities accepted. Signal-specific OTEL trust and
client identity take precedence over generic values. Strict FIPS evidence must
include `TestOTLPThreeSignalsAndHTTPPrivacy`, `TestExporterTLSConfiguration`,
and the telemetry/model-risk packages.
`TestObjectStorageCorporateTLS` must complete 1 authenticated S3 Object Lock
request using the corporate CA and reject a non-approved cipher configuration.

K20 release selection: generate 4 Helm overlays (platform/meter-agent ×
standard/FIPS) and a 27-subject runtime catalogue from verified subjects.
`tests/e2e/release-values.sh` must lint/render all 4 profiles with 0 missing
expected image references. Include values, rendered manifests and their measured
hashes in the signed archive; reject 1 changed digest or 1 missing rendered image.

Owner: hardening. These sections are independent of identity, training, model
risk and DR scenarios. Record exact commit, run ID, environment and UTC time.
A render or unit result must never be presented as a live cluster result.

| ID | Executable checks | Numeric acceptance | Artifacts |
|---|---|---|---|
| K5 | Release image inventory, signature/provenance verification, SBOM/VEX validation | 100% of published standard/FIPS image subjects have verified signatures and isolated provenance; 2 SBOM formats per architecture; 1 VEX (or explicit clean-scan disposition) and scan report per architecture; 0 missing subjects; 0 unresolved critical findings | Immutable image inventory, verification output, CycloneDX, SPDX, OpenVEX, scan JSON |
| K8 | Corporate CA/proxy TLS test, chart/private policy negative fixtures, live namespace egress probe | 100% of component/workload container types receive bundle/proxy; 0 accepted untrusted certificates; 0 public Ingress classes/Service types; 0 successful direct public egress attempts out of 3 within 30s; at least 1 successful HTTPS call through proxy with corporate root | Policy test JSONL, rendered audit, live probe result and namespace audit |
| K9 | Strict FIPS key-path tests, startup downgrade refusal, TLS protocol rejection, namespace CIS profile | 0 non-approved cryptographic operations in exercised paths; 0 successful starts with FIPS disabled; 0 TLS 1.0/1.1 handshakes; 0 critical CIS profile findings; at least 1 Pod/template inspected per chart and live namespace | FIPS JSONL, startup negative result, TLS result, CIS JSON |
| K20-evidence | Evidence packaging, signature verification and tamper rejection | 100% of required scenario IDs and referenced artifacts included; 0 skipped/failed scenarios accepted; 100% SHA-256 hashes match; 1-byte tamper causes verification failure; archive generation under 60s for up to 128 MiB per artifact | run.json, control-matrix.json, SHA256SUMS, signed tar.gz and Sigstore bundle |

Drivers: `tests/e2e/bank-hardening.sh` runs render/unit checks and optionally
read-only live CIS auditing; `go run ./tests/e2e/hardening` audits stdin JSON/YAML.
`tests/e2e/network-probe.sh` runs the live proxy/egress probe in an isolated
`cozyai-hardening-probe*` namespace (and cleans it up); set `PROBE_IMAGE` to the
CI-published probe image and select kubeconfig/context before running. The same
driver runs in CI with an enforcing Calico CNI. The release workflow gathers
scan/SBOM/provenance artifacts. `make evidence`
packages an actual run directory and requires successful cosign signing.
K20 here covers only evidence; disconnected installation duration and hardware
specifications belong to the installation task. No GPU is required for these
scenarios. RDMA/NCCL hardware qualification is not claimed by these drivers.

The approved SSH profile is exercised under strict Go FIPS, including negative
Curve25519, ChaCha20 and HMAC-SHA1 negotiation. FIPS browser WebSocket requests
must return HTTP 503 (RFC 6455 mandates SHA-1); SSH and TLS TCP remain available.
The CLI, pod-access and sandbox API are included in startup and release coverage.

Identity integration extends K8/K9 with corporate JVM trust/proxy checks in
`identity.yml` (read-only, non-root config CLI; invalid proxy must fail) and a
CIS audit of the rendered nested OpenBao 0.30.8 chart: 0 findings and at least
1 Pod template. The producer requires that OpenBao audit in the release pack.

Hardening bootstrap contract: Flux post-render tests must cover all four managed
releases (Kueue, agent-sandbox, meter-agent, Spegel), preserve image/args/credentials,
override conflicting corporate env, and retain original resource names (0 misses).
The pinned Spegel configuration init container receives the same trust/proxy.
Node-runtime trust and Helm cleanup hooks are separate node-administration controls.

Hardening integration with agents/AISystem: the release inventory must contain
27 image subjects (22 Go standard/FIPS variants and 5 Python engine images),
11/11 startup downgrade refusals, a passed real-Valkey agent quota test (exactly
10 admitted requests out of 100 concurrent attempts), and corporate CA/proxy
projection into all three evaluation engine Job paths. Python engine images
must pass real amd64/arm64 runtime checks with read-only rootfs and non-root UID;
their cryptographic libraries are explicitly outside the Go FIPS certificate.
Evaluation/red-team packaging runtime checks require setuptools >=80.10.2,
vendored jaraco.context >=6.1.0 and wheel >=0.46.2 in both architectures and all
three red-team interpreters (0 vulnerable versions accepted). Driver:
`images/python/check-packaging.py`; the 78.1.0 negative fixture must fail.
All six Python-based runtime components (including both downloader variants)
must load OpenSSL >=3.5.10 and include the actual Debian libssl3t64 metadata:
0 older loaded libraries accepted. Driver: `images/python/check-openssl.py`.

Training runtime hardening (same K5/K9 scope): the distroless CUDA image must
complete 2 real CPU LoRA optimizer steps, write optimizer and scheduler state,
and resume to exactly step 3 under non-root/read-only constraints, with 0 model
downloads. Driver: `tests/e2e/training-runtime.py`. NCCL backend presence is a
build check only; CUDA 13.2 driver compatibility, GPU execution and RDMA provider
operation remain hardware-probe checks, not passed results from the CPU stand.

Kubernetes transport hardening: 0 configuration factories may omit the shared
policy; 0 unapproved TLS 1.2 handshakes and 0 disabled certificate-verification
configs are accepted. Corporate roots must preserve cluster roots, HTTP/2 and
authentication; SPDY exec retains its upgrader and receives the same TLS policy.
Strict FIPS evidence must include the Kubernetes corporate-root and factory-guard
tests. These checks exercise real client-go transports, not just the process
HTTP default.

K9 trust rotation: cluster CA files and corporate bundles must revoke and restore
trust for new requests within 3 seconds each, including pooled HTTP/2 connections.
HTTPS proxy and API server identities are verified independently; 0 proxy
connections may bypass certificate verification. Both tests are required in
strict FIPS evidence. Existing active streams require reconnection to revalidate.

Hardening JWK parsing bound: RSA modulus sizes 2048 and 4096 bits are accepted;
4097 and 8192 bits are rejected before RSA verification (2/2 oversized rejections).
`TestJWKRejectsOversizedRSAModulus` must pass in strict FIPS release evidence.
