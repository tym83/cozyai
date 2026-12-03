# External-provider accounting

Azure OpenAI and AWS Bedrock agent routes use the platform's token journal,
`internal/rating`, meter ledger and Valkey admission. Provider and model form a
price identity: an internal model with the same name cannot price an external
call. External calls require an effective price, matching UsagePolicy currency,
a durable journal and shared admission. Missing dependencies fail closed.

## GitOps configuration

Use negotiated bank prices, not the illustrative values below. The existing
`ai.aenix.io/rate-card-series` annotation selects the tenant's RateCard series.
RateCards are immutable; publish a new version for a future effective date.

```yaml
apiVersion: ai.aenix.io/v1alpha1
kind: RateCard
metadata:
  name: bank-external-v1
spec:
  series: bank
  effectiveFrom: '2027-01-01T00:00:00Z'
  currency: USD
  externalTokens:
    azure:
      bank-chat:
        inputPerMillion: '2'
        outputPerMillion: '6'
        cachedInputPerMillion: '0.2'
    bedrock:
      bank-chat:
        inputPerMillion: '2'
        outputPerMillion: '6'
        cachedInputPerMillion: '0.2'
        cacheWriteInputPerMillion: '2.5'
---
apiVersion: ai.aenix.io/v1alpha1
kind: UsagePolicy
metadata:
  name: default
  namespace: tenant-bank
  annotations:
    ai.aenix.io/rate-card-series: bank
spec:
  organization: bank
  currency: USD
  externalProviderBudgets:
    azure: {amount: '1000', period: month}
    bedrock: {amount: '500', period: month}
```

The operator also creates a `default` UsagePolicy in `tenant-bank-prod` and
`tenant-bank-nonprod`, with `organization: bank`, the same currency, and the
appropriate series annotation. Root provider caps cover exactly these three
namespaces. Child provider caps can impose additional restrictions. Without
`organization`, caps apply only to that tenant namespace. APIKey organization
labels cannot change this scope. Only the operator may write UsagePolicy.
Key budgets, tenant budgets and provider caps are cumulative, not alternatives.

## Usage and pricing

Usage events include `provider`, `model`, `rateCardSeries`, cache-read and
cache-write counts, and the trusted gateway's immutable `ratedCost` snapshot.
Normal input excludes both cache categories for pricing. Absent cache prices
fall back to the regular input price. Money uses exact rational arithmetic and
nine decimal places at persistence boundaries, consistent with internal usage.

Azure prompt tokens include cached tokens; Bedrock Converse input tokens do
not include cache-read/write categories, so the adapter adds those categories
to normalize total input. See [Azure prompt caching](https://learn.microsoft.com/azure/ai-foundry/openai/how-to/prompt-caching)
and [Bedrock prompt caching](https://docs.aws.amazon.com/bedrock/latest/userguide/prompt-caching.html).

A successful provider response is accounted before result DLP or RAG grounding.
A blocked answer still consumed provider resources. DLP before egress consumes
no external usage. Journal replay and meter retries use the attempt ID for
idempotency. PostgreSQL updates daily provider totals in the same transaction
as the first insertion of each event. AEP showback rows use category `AI` and
provider/model tags; the tenant remains the ledger account.

## Ambiguous outcomes and operations

A lost response or missing/malformed usage can mean the provider executed the
request. The gateway retains a conservative budget hold, records
`uncertain: true` and `estimated: true`, and stops automatic external retry.
This is not a charge for invented tokens: meter ledger charges exclude such
records, and showback displays zero cost with accounting-state and reserved-cost
tags. The hold counts toward admission for its budget period. Reconcile it with
provider records under the bank's operational process; automatic cloud invoice
reconciliation and historical event rewriting are not provided.

Provider credentials and their rotation remain bank-managed Kubernetes Secrets.
The gateway caps generated output at 2048 tokens and reserves a conservative
input bound from the transmitted text plus protocol overhead. Unsupported
provider response formats fail closed. Actual cloud billing may include taxes,
regional premiums or non-token products; configure negotiated token prices and
reconcile cloud invoices separately. This feature does not access cloud billing
accounts or change IAM policies.

## Verification

Unit tests cover provider/model and series isolation, cache arithmetic,
immutable historical quotes, organization boundaries and uncertain showback.
PostgreSQL integration checks event round-trips, replay and daily totals.
Shared admission tests run against real Valkey in CI, including three replicas,
200 attempts and independent provider/organization scopes. No GPU or RDMA path
is involved. Stand acceptance is described in `tests/scenarios/k-bank.md`.
