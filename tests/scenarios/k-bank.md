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
