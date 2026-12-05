# Organization AI policy and public API

An AEP tier declares one `ai.aenix.io/v1alpha1` `AIOrganizationPolicy`, named
`default`, in `tenant-<organization>-<prod|nonprod>`. The namespace is the trust
boundary. The CRD enforces the singleton name. Configuration remains in Kubernetes;
the database stores runtime keys and usage only.

```yaml
apiVersion: ai.aenix.io/v1alpha1
kind: AIOrganizationPolicy
metadata:
  name: default
  namespace: tenant-bank-prod
  annotations:
    ai.aenix.io/managed-by: gitops
spec:
  allowedModels:
    names: [approved-model]
    selectors:
      - matchLabels:
          bank.example/catalog: production
  modelRequirements:
    requireApproved: true
    requireSigned: true
    maxRiskClass: high
  externalProviders: []
  guardrails:
    policy: default-bank
    failMode: closed
  contentLogging: hashed
  dedicatedGateway: false
```

Names select catalog Model/ClusterModel names; selectors match their labels.
Names and selectors are ORed; an empty selection denies all. Every active and
mirrored endpoint revision, selected LoRA adapter and its base model must pass.
Published aliases never bypass catalog checks. Evidence must match the current
model generation and pinned digest. Approval is re-read, including deletion and
expiry; signatures require current `SignatureVerified=True` and a verified signer.
The platform catalog classifies models with `ai.aenix.io/risk-class`:
`minimal < limited < high < unacceptable`. Missing classifications are denied.
Catalog writers must be trusted to assign classifications and selectors.

External entries contain `name` (the configured gateway provider name) and
`maxDataClassification`: `public < internal < confidential < restricted`.
The APIKey's tenant-local AISystem label `ai.aenix.io/data-classification` is the
source classification, never a caller-supplied HTTP header. Missing AISystem
attribution defaults to restricted; an unclassified referenced system is denied.
External model names must also appear in `allowedModels.names`. External models
are conservatively high risk and cannot satisfy required catalog approval or
signature evidence. The global provider tenant/region allowlist still applies.

`guardrails.policy` references the existing AIGuardrails CRD, in the same namespace.
Its named policy supersedes the legacy per-model binding. `failMode` controls
inspection failure; failure to persist the required content/audit record always
closes access. A transport failure may open only with `contentLogging: off` and
a durable failure audit. `contentLogging` overrides the AISystem logging mode:
`off`, keyed `hashed`, or `encrypted-full` using the existing per-system transit
key and crypto-destruction lifecycle. Non-off logging requires a guardrails
reference for AISystem attribution. The referenced AISystem must have its content
key lifecycle finalizer. Streams use the guardrails buffered inspection path.

The gateway reads the current policy on admission and after cold-start waiting.
Policy tightening applies to existing keys and new requests without restart;
already admitted requests may finish. Enterprise tier namespaces fail closed
when the policy is missing or deleting, or the API server is unavailable.
Cloud namespaces without a policy retain their existing behavior. Governed agent,
file and asynchronous batch routes currently return `organization_route_not_supported`;
ordinary synchronous and streaming inference routes are supported.

APIKey issuance requires an explicit allowlist whose resolved targets pass the
policy. Denied declarative keys get `Failed`/`Synced=False` before material is
written; existing projected keys are revoked when validation fails. Revocation
and expiry remain possible. Gateway HTTP issuance validates before generation.

## Gateway acknowledgement

Only the running gateway writes `status.observedGeneration` and the `Enforced`
condition. `Enforced=True` means that generation has been loaded by the applicable
shared/dedicated gateway. A configured guardrails service must echo the policy
UID and generation on its policy probe; an older service cannot be acknowledged.
AEP must compare **both** observed generations with `metadata.generation` and
require `status.conditions[type=Enforced].status == True`. A spec update alone
never acknowledges itself. Conflict-checked status updates prevent stale writers
from acknowledging a changed spec. This is a configuration acknowledgement, not
a promise that inference capacity or every dependency remains available forever.
Readiness is reconciled every two seconds; new requests always re-read policy.

Stable denial codes use the OpenAI error shape. Policy/backend unavailability:
`organization_policy_unavailable` (503). Denials (403):
`organization_gateway_mismatch`, `organization_model_not_allowed`,
`organization_model_evidence_missing`, `organization_model_not_approved`,
`organization_model_not_signed`, `organization_model_risk_exceeded`,
`organization_external_provider_denied`, `organization_key_models_required`,
`organization_route_not_supported`. Metrics:
`cozyai_organization_policy_denials_total{code}` plus existing gateway error metrics.

## Dedicated gateway through Helm

Add an entry to the **existing platform release**, in its management namespace:

```yaml
gateway:
  dedicated:
    tenant-bank-prod:
      ingress:
        enabled: true
        domain: bank-prod.example.com
        tlsSecret: bank-prod-ai-tls
```

This renders Deployment, Service, ConfigMap, PDB and NetworkPolicy
`cozyai-gw-tenant-bank-prod`; the ingress host is `ai.bank-prod.example.com`.
It uses the same platform credentials, limits backend and identity configuration,
but separate pods, selectors and spool. Set the tier policy's `dedicatedGateway`
to true. The shared gateway then denies the tier; the dedicated gateway denies
all other tiers, including administration and organization inventory requests.
For a second tier, add a second entry. GitOps must reconcile the values and policy
together. Until the instance starts and acknowledges the generation, AIReady stays
Pending. Removing an entry does not automatically change the policy. Duplicate
shared/dedicated ingress domains are rejected by Helm. This path is Helm-tested.

## Read-only organization API

`GET /v1/organizations/{org}/ai/{models,endpoints,keys,systems,evaluations,usage}`
accepts the user's OIDC bearer token (Keycloak issuer/audience validation), or the
configured corporate identity flow. Gateway API keys and Kubernetes service
accounts do not grant organization inventory rights. `?tier=prod|nonprod` selects
the namespace; default is nonprod. `X-Tenant` cannot override it.

Exact signed groups `aep-{org}-{role}` (optionally one leading `/`) authorize:

| Role | Resources |
|---|---|
| developer, platform, approver | All six read-only resources |
| auditor | systems, evaluations |
| finance | usage |

Global platform-team, project groups and roles in another organization grant no
implicit access. Responses use `{object:"list", organization, tier, data}` and
`Cache-Control: no-store`. Usage returns current UTC calendar-month token totals
by model/batch, filtered by tenant in SQL. Keys are runtime metadata only: name,
id, public prefix, owner, allowedModels, expiresAt, revokedAt; never material,
HMAC, pepper, Secret references or arbitrary annotations. Object lists project
name/namespace/generation/managedBy/readOnly and bounded status fields. All writes
return 405; there is no policy mutation route. Thus GitOps policies cannot be
changed by this API or a UI using it; changes go through Git/AEP governance.

The guardrails service uses one organization-policy snapshot per request, so a
concurrent update cannot mix one generation's filter reference with another
one's failure or logging mode. The next request resolves the new generation.
Direct Kubernetes clients are bounded at 20 QPS with burst 40 per service replica;
the real-API load test uses identical settings and keeps the 1500ms p95 gate.
Complete the gateway and guardrails rollout before enabling AEP policy objects.
