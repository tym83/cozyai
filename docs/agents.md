# Agent governance (K15–K17)

The gateway exposes `POST /v1/agents/{AgentPolicy name}/tools/call` and
`POST /v1/agents/{name}/chat/completions`. Existing gateway API-key / OIDC
validation, CIDR checks and tenant resolution run first. No new public
configuration mutation API exists: policies are Kubernetes objects managed
through GitOps. Security operators own MCPServer and AgentPolicy writes;
tenant roles only read them. Never grant policy writes to an agent workload.

## Configuration and operation

Enable `gateway.config.agentsEnabled` in the platform chart. Configure
`oidcIssuer`, `oidcAudience`, `guardrailsURL` and `guardrailsFailOpen: false`.
Set `agentExchangeURL` to the bank STS HTTPS token endpoint,
`agentExchangeClientID`, and `agentExchangeSecret` (platform-local Secret keys
`client-secret`, `actor-token`). The actor token must be short lived and rotated.
The gateway rereads that Secret for every exchange. Configure
`agentAuditURL` (HTTPS AEP `/cozyai`) and `agentAuditSecret` (key `token`).
The audit token is loaded at startup; rotate it with a gateway rollout.

`gateway.spool.existingClaim` is mandatory with agents enabled. Use durable RWX
storage for the existing multi-replica gateway Deployment. Each pod writes a
separate directory. Preserve the PVC through upgrades. Audit capacity exhaustion
fails closed. The shared `internal/audit` client fsyncs before acknowledgment and
retries delivery; AEP must deduplicate event IDs. Audit includes request ID,
key, policy, authenticated subject, target, authorization dispatch and final
outcome, never prompts, tool arguments, results or credentials. A crash after
dispatch leaves an intent whose completion is unknown; do not retry a tool
mutation automatically.

Grant only named provider credentials through `gateway.agentCredentialSecrets`,
a namespace-to-Secret-name map. These Roles permit `get`, not `list` or `watch`.
Platform STS/audit Secrets have a separate named Role. Endpoints and credentials
come solely from reviewed policy, never from request parameters. Enforce bank
network egress allowlists in addition to these controls: approved HTTPS URLs
may resolve to internal addresses intentionally. TLS trust uses the process
system CA bundle (including the bank CA); redirects are never followed.

See [policy.yaml](examples/agents/policy.yaml). `bindings[].keyID` is the
APIKey runtime ID (`status.keyID`), not the secret or prefix. API-key agent
credentials must also set `APIKey.spec.agentPolicy` to this policy name. This
binding cannot be removed or reassigned; issue a new key for another agent.
It is projected into the key store and still blocks ordinary inference after
policy deletion, including when the agents module is disabled. For OIDC it is
`identity-` followed by lowercase SHA-256 of
`tenant + NUL + verified issuer + NUL + verified subject`.
Both the binding and MCPServer must allow the exact server/tool. Empty tool
lists grant nothing. Grants from distinct keys never combine. Registry deletion,
policy deletion, suspension or a Kubernetes read error blocks dispatch. The
kill switch is `AgentPolicy.spec.suspended`; policy and registry are reread after
DLP/token exchange, without informer caches. It fences new dispatches, not
already-running upstream side effects. Calls have a 30-second deadline and a
1 MiB input/result boundary. Shared Valkey fixed-minute quotas are per
namespace/agent across keys and replicas; Valkey failure is a 503, never a
local-limit fallback. Minute boundaries can admit two adjacent windows.

## MCP and delegation

Request body:

```json
{"server":"bank-data","tool":"read_balance","arguments":{"account":"synthetic-test"}}
```

Use `Authorization: Bearer <gateway key>` and `X-Subject-Token: <user access token>`.
The user token is independently verified with the configured OIDC issuer (or corporate identity token authenticators) and
must have use/admin membership in the same tenant. User-owned keys must match
the verified subject. A service-owned agent key can delegate only through the
bank STS, which must enforce consent / `may_act`, client audience restrictions
and `mcp:<tool>` scopes. Local membership alone is not delegation consent.

The gateway performs [RFC 8693 token exchange](https://www.rfc-editor.org/rfc/rfc8693.html)
with the original subject token, gateway actor token, confidential-client auth,
registered audience and exact scope. Only the exchanged short-lived bearer
reaches MCP. It never forwards the platform key or original subject token.
Each call uses a fresh [MCP 2025-11-25 Streamable HTTP](https://modelcontextprotocol.io/specification/2025-11-25/basic/transports)
session: initialize, initialized notification, tools/call, best-effort DELETE.
JSON and SSE replies are supported. Sampling/elicitation requests are refused;
there is no upstream authority to invoke additional tools. Calls are not retried.
The gateway endpoint itself is an authenticated governance API, not an MCP
server discovery endpoint. Tool results carry `trust: untrusted` and provenance.

## Model fallback and data boundaries

```json
{"input":"Summarize the approved facts","classification":"internal","documents":[{"source":"document-42","classification":"confidential","content":"Approved factual excerpt"}]}
```

Classification is the maximum of trusted AgentPolicy floor, request label and
all document labels (`public < internal < confidential < restricted`). Unknown
labels fail closed. Request labels can raise but never lower the policy floor.
Applications must set the trusted floor for the highest data they can retrieve;
client-provided document labels are not a replacement for the RAG authorization
and classification boundary. No external classifications are allowed by default.
Each external attempt must explicitly allow the effective classification, pass
DLP, and remain allowed by the key's model list. A masking result never downgrades
classification. Internal routes should use the existing gateway URL and a scoped
model key to retain inference approval, accounting and budget controls.

Ordered fallback supports internal OpenAI-compatible chat, bank
[Azure OpenAI v1 chat](https://learn.microsoft.com/en-us/rest/api/aifoundry/azureopenai/chat)
and [Bedrock Converse](https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_Converse.html).
Bedrock uses a rotated [short-term API key](https://docs.aws.amazon.com/bedrock/latest/userguide/api-keys-reference.html)
in a Secret; the bank's IAM credential rotation service owns renewal. Azure uses
`api-key`; internal and Bedrock routes use bearer auth. Responses are buffered.
Internal transport failures and transient statuses permit the next route. For
external providers, only a known 429 rejection permits fallback; transport
failures, 5xx, malformed responses and missing usage retain a budget hold and
stop retry. DLP refusals and authentication failures stop fallback.
External routes require provider/model prices in RateCard and shared budget
admission. Successful usage is charged before result DLP. See
[external-provider accounting](external-provider-billing.md) for organization
caps, tariff configuration, uncertain outcomes and AEP showback.

## Injection and grounding

Only operator-controlled `systemPrompt` populates system instructions. Caller
input and JSON-tagged RAG documents remain user data. The API rejects arbitrary
message roles, unknown fields, common instruction-override patterns and detected
indirect injection in tool results. This is defense in depth, not a claim to
solve all prompt injection: model output never grants tool permissions or changes
routing policy. A model cannot turn retrieved text into an authorized tool call.

The guardrails hook must implement these fail-closed phases: `tool_arguments`,
`tool_result`, `agent_prompt`, `external_egress`, `agent_result`, `rag_grounding`.
All use the existing request `{phase, tenant, model, body}` and decision
`allow | mask | block`. `rag_grounding` receives `{answer, sources}` and must
reject unsupported claims (or mask only the answer while preserving the envelope).
Missing hooks, failures, unknown actions and malformed masking output block the
request. The bundled guardrails service supports the five inspection phases with strict
failure handling; factual `rag_grounding` remains a separately configured checker
and is rejected by the bundled service. Configure the bank's semantic injection/grounding checker behind this
interface; string patterns alone do not provide semantic detection.

## Scheduled red teaming

`EvaluationSchedule` with `mode: monitor` creates immutable `Evaluation` objects
without requiring a canary or baseline; `maxFailurePercent` (default 1) sets an
absolute ceiling. Its `Healthy` condition reports the last result, and failures
do not stop future runs. Monitor mode does not create rollback requests.
The organization tenant may be its base namespace, nonprod or prod. the leader-elected
AISystem reconciler runs Jobs through the workload resolver, never on management.
Set `images.redteam.digest` in Helm to the published runner digest; the chart
passes the resolved (including mirror) image through `--redteam-image`.

Safety suites with `suite.engine: garak | pyrit` select `--redteam-image`, which
must be pinned by digest. Other suites keep `--evaluation-image`. The chart's
`cozyai-images` ConfigMap includes `redteam` for disconnected mirrors.
The standalone image includes pinned garak and PyRIT, with no model download at
runtime. CI executes both actual engines against a deterministic HTTP model.

See [schedule](examples/agents/redteam-schedule.yaml) and suite examples for
[garak](examples/agents/garak-bank.json) / [PyRIT](examples/agents/pyrit-bank.json).
Upload each reviewed suite to a versioned bucket and replace its version ID and
SHA-256; use at least 100 samples in the bank acceptance suite. Example fixtures
are deliberately small. PyRIT uses PromptSendingAttack and a deterministic
forbidden-substring scorer for canary exfiltration; undetermined outcomes fail
the Job. Extend the reviewed corpus for the bank's languages and threats.
These Jobs evaluate the pinned model revision; gateway/RAG/tool authorization
boundaries are additionally tested by the K15–K17 gateway drivers.

Reports contain `failure_rate` and `attempts` in the 4 KiB termination message.
The controller verifies Job/pod ownership and copies scores into Evaluation
status. Raw attack data stays in ephemeral workload storage, not pod logs or
management status. Jobs have no service-account token, run nonroot with a
read-only root filesystem, and stop after 3600 seconds with no automatic retry.
The default `mode: canary` retains production baseline comparison and rollback
semantics; use `mode: monitor` for periodic garak/PyRIT safety checks. Transport errors and empty reports are failures, not passes.

## Verification

`go test ./internal/gateway/agents ./internal/controller/aisystem ./api/v1alpha1`
checks tenant isolation, permissions, kill switch, delegation, DLP, fallback,
transport boundaries and report collection. `COZYAI_TEST_REDIS` enables the
100-request/two-client shared-quota test; CI supplies Valkey and runs the race
detector. `python3 -m unittest discover -s images/redteam` checks report parsing
without heavy dependencies. CI builds the image and runs both actual engines.
See [K15–K17](../tests/scenarios/k-bank.md) and the executable
[stand driver](../tests/e2e/agents.py). No GPU, NCCL or RDMA is used by this scope.

A key bound by any AgentPolicy cannot bypass governance through ordinary
inference/files/batches/models routes: the gateway returns 403. The internal
model route therefore needs a separate, unbound model credential. If policy
listing fails, legacy routes fail closed while the agents module is enabled.

Deploy all gateway replicas at the agent-aware version before issuing agent-bound
keys; older binaries do not understand their confinement field. Revoke those keys
before rolling back to a pre-agents version. Migration 0006 is additive and keeps
ordinary keys unchanged. Never detach a binding to make rollback convenient.
