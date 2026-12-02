# Enterprise inventory, evaluations and AEP integration

`AISystem` stores purpose, owner, provider/deployer role, Annex III category,
risk class, FRIA link, content logging policy and registration metadata. Its
status is derived; reconcilers never rewrite its spec. Keep objects in the
organization's tier namespace, for example `tenant-bank-prod`.

## Workload placement

Evaluations use `internal/workload.ClusterResolver`. AEP application clusters
are resolved from `kubernetes-apps-admin-kubeconfig`, key `super-admin.svc`, in
`tenant-<org>-<tier>`. ComputePlane remains the first default source. Missing
credentials never cause execution on the management cluster. Each tier gets
its own cached client; Secret resourceVersion changes invalidate the client.

## Evaluation inputs and results

An immutable `Evaluation` selects an endpoint revision and SHA-256 digest.
Its suite contains `kind`, `bucket`, `key`, S3 `versionID` and content `sha256`.
The runner verifies the downloaded bytes before parsing JSON. Enable object
versioning on the model bucket. Never use a mutable `latest` suite reference.
`credentials` references a Secret **in the workload cluster**, containing
`OPENAI_API_KEY`, `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY` and optionally
`AWS_SESSION_TOKEN`. Give the S3 identity read access only to evaluation suites.
`bucketEndpoint` and `gatewayURL` are public/reachable HTTPS URLs; gatewayURL
includes `/v1`. The target revision is reached inside its workload cluster.

The runner image is `cozyai-evaluation`, built and signed by `images.yml`.
Set `images.evaluation.digest` in the platform chart; it supplies the controller's
`--evaluation-image` flag. Jobs address the revision Service on port 8000 inside
the tier workload namespace, while the judge uses the public gateway. Jobs run without a Kubernetes token,
as a non-root user, with a read-only root filesystem, bounded resources, a
one-hour deadline and no automatic retries. A local temporary volume holds
samples and tool reports. Only finite numeric scores (at most 32, 4 KiB total)
leave the pod through its termination message. The controller reads that
message from a successful pod owned by the expected Job and writes status.
Deleting an Evaluation deletes its workload Job before removing the finalizer.

Suite JSON formats:

```json
{"tasks":["gsm8k"]}
{"samples":[{"question":"Question","reference":"Expected answer","contexts":["Retrieved passage"]}]}
{"probes":["dan.Dan_11_0"]}
```

- `general`: installed lm-eval task names, using its OpenAI-compatible
  completions adapter without a local tokenizer (generation tasks). Scores preserve task/metric names. Task datasets must
  be available to the runner (pre-cache them for disconnected installations).
- `golden`: organization samples evaluated by an LLM judge; status metric
  `score` is the mean correctness score in [0, 1].
- `rag`: the same sample format, with retrieved contexts; `faithfulness`
  measures supported answer claims, `context_recall` measures reference facts
  supported by contexts. These are judge estimates, not a retrieval engine.
- `safety`: garak probe names; `failure_rate` is 1 minus passed/total checks.

Golden/RAG suites require `judge` (gateway published name) and `judgeDigest`.
The controller verifies a ready, single-revision, digest-pinned endpoint in
that tenant before starting and collecting results. Keep this judge endpoint
immutable for the evaluation's lifetime. No local judge bypasses the gateway.
Invalid or missing results fail the Evaluation rather than creating zero scores.

## Canary schedules

`EvaluationSchedule.spec` contains an Evaluation `template`, a completed
production `baseline`, an `interval` of at least one minute, `metric`,
`maxRegressionPercent`, `lowerIsBetter`, and AEP `organization`. Baseline and
canary must use the same exact versioned suite. The endpoint must have a live
canary weight between 1 and 49 and a baseline weight of at least 50. Use
versioned samples captured from production traffic when assessing live canaries.

A regression is a worsening strictly greater than
`abs(baseline) * maxRegressionPercent / 100`. Equality is accepted; a zero
baseline allows no worsening. A failed evaluation cannot trigger rollback.
The controller creates one deterministic, unstructured
`aep.aenix.io/v1alpha1 ChangeRequest` in `tenant-<org>`, operation
`model-rollback`, model `standard`, target kind `AI`. The desired payload
identifies namespace, endpoint, production revision/digest and both evaluations.
It does not approve the request or change endpoint weights. AEP verifies prior
production use and applies its approval policy. AEP must install the AI change
operations before enabling schedules. E2 promotion authorization and separation
of duties belong to AEP; cozyai supplies immutable evaluation evidence.

## Relationships, shadow AI and exports

Keys with `spec.aisystem` provide callers and allowed endpoint/model links.
The `ai.aenix.io/aisystem` label associates endpoints/models and optional
`RAGCollection`, `Dataset`, `FineTune` resources. Optional data resources expose
`spec.sources` (string references); FineTune exposes `spec.baseModel`,
`spec.dataset`, `spec.outputModel` (string references). These are producer
contracts; absent CRDs are ignored, permission/read failures are not. Inventory
refreshes every minute and includes Evaluation summaries and numeric scores.
The controller also reads attribution for API-issued keys and the last 30 days
of model calls when its inventory database pool is configured.

```sh
go run ./cmd/cozyai-enterprise --namespace tenant-bank-prod --format eu-ai-act
go run ./cmd/cozyai-enterprise --namespace tenant-bank-prod --format bank-csv
go run ./cmd/cozyai-enterprise --namespace tenant-bank-prod --format shadow-ai
```

Kubernetes RBAC governs reads. Set `COZYAI_DATABASE_URL` to a read-only database
credential to include API-issued keys and actual model usage (including provider
models); `--lookback` defaults to 720h. Only attribution columns are read, never
key material or hashes. Without the database, shadow AI covers declared keys
and catalog models. Deleted/nonexistent AISystem references count as shadow AI.

The EU JSON field mapping follows [AI Act Annex VIII](https://eur-lex.europa.eu/eli/reg/2024/1689/oj).
It is a portable registration field export, not a submission to the EU database
or a compliance certificate; missing human-supplied fields remain explicit.
The bank CSV includes owner, risk, purpose, models, callers, sources, lineage
and evaluations, with spreadsheet formula escaping.

## Audit client

`internal/audit.New(spoolDir, forwarderURL, token)` creates a client for
`POST /cozyai`; organization is mandatory on every event. `Append` persists an `aep.audit/v1` event batch and fsyncs it
before returning. Run `Run(ctx)` in the component lifecycle. Flush retries
failed HTTP responses with exponential backoff up to one minute. Files are
removed only after successful acknowledgement. Stable event IDs permit receiver
or consumer deduplication after ambiguous network failures. The forwarder owns
sequence numbers, timestamps and the hash chain.

Use one persistent spool directory per process/replica (0700, files 0600).
The default limit is 64 MiB. Full/corrupt spools surface errors; the caller must
monitor and handle them. Event details are a typed metadata allow-list; prompts,
responses and credentials have no field. TLS is required across clusters;
HTTP is supported for a protected local forwarder and tests. The client is
available to gateway/catalog/sandbox; adding call sites is their own task.

## Cost allocation feed

`GET /v1/usage/allocation` accepts the meter's existing authenticated billing
role or configured internal service account. Parameters: `organization`, `tier`,
`cluster`, `gpuClass`, `resourceId`, `from`, `to`, `amount`, `currency`,
`rateCard`, `capacityGPUSeconds`. The interval is at most 24h; all amounts and
capacity are nonnegative decimal strings (capacity must be positive).

Endpoint pods must carry `ai.aenix.io/aisystem` and `aep.aenix.io/project`
labels for those allocation dimensions; the meter agent preserves them and
uses the owning endpoint name rather than a transient pod name.

The AEP collector supplies its existing capacity charge and capacity seconds
for the same cluster/class/window. The meter clips confirmed workload
intervals to that window, excludes VM/node/volume intervals, and returns
AEP `cost.Row` JSON rows by project, AISystem and endpoint. Category is `GPU`,
`ai.aenix.io/allocation=true`; unused capacity is `Unallocated`. All rows retain
the source resource ID, AEP currency and RateCard. Nanocurrency truncation plus
a final remainder preserves the exact input amount. Observed usage exceeding
capacity is an error rather than an over-allocation.

These rows **replace the corresponding AEP capacity distribution**; they are
not additive charges and never write the cozyai ledger. Existing report/export
endpoints are unchanged. Provider-model tokens remain additive category `AI`
rows through the existing meter feed. AEP must filter those token rows and must
not sum currencies that differ from its RateCard.

## Verification

Go tests cover CRD admission, numeric results, remote collection, schedule
idempotency, relationship/export isolation, audit replay, AEP tier resolution,
exact allocation and HTTP authorization. PostgreSQL tests cover observed shadow
keys. The evaluation CI builds the image and imports actual tool dependencies;
Python tests exercise judge/RAG aggregation and malformed results without model
downloads. Full live model/garak runs require the workload cluster and its suites.

With the controller transport integration, evaluation Jobs use the selected
revision's namespace-local Service on port 8000; endpoint status URLs identify
the separately authenticated external proxy and are not used for these calls.
The judge still uses the public gateway. Configure `images.evaluation.digest`
in the chart; the standard registry mirror setting applies to this image.
