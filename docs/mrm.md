# Model risk and US control evidence

MRM adds control evidence for the bank acceptance profile in `tests/scenarios/k-bank.md`.
It does not certify regulatory compliance. SR 11-7 is the requested inventory
profile; legal owners must assess applicability of later guidance, including
[SR 26-2](https://www.federalreserve.gov/frrs/guidance/supervisory-guidance-on-model-risk-management.htm).
The original [SR 11-7 inventory guidance](https://www.federalreserve.gov/boarddocs/srletters/2011/sr1107a1.pdf)
and [NIST AI RMF / AI 600-1](https://www.nist.gov/itl/ai-risk-management-framework)
are source references for the exports.

## Independent validation and promotion

An AISystem represents one independently validated model digest. Use separate
AISystems for variants requiring different validation. Keep retired records for
inventory/audit evidence; deleting Kubernetes objects removes live export history.

```yaml
spec:
  modelRisk:
    tier: 1
    developer: oidc-subject-developer
    validator: oidc-subject-independent-validator
    validationStatus: Approved
    reportReference: https://evidence.bank.example/validation/credit-2026
    digest: sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
    validUntil: '2027-01-01T00:00:00Z'
```

Tier is 1–3. Tier 1/2 require Approved, different nonempty identities, an HTTPS
report, digest and future expiry. Missing classification fails closed. Tier 3
waives independent approval and does not require validator/report/expiry fields,
but still binds promotion to the classified digest. Pending tier 1/2 records may
be incomplete; they remain blocked until all required evidence is present.
The inventory controller publishes `IndependentValidationReady` every <=60 s.
AEP's `model-promote` automatic check must require True, matching
`observedGeneration`, matching requested digest and unexpired validation at
**both approval and apply**. Missing/stale/unknown conditions deny. The reference
consumer is `internal/mrm.CheckPromotion`; no AEP tables or approvals are written.
The AEP handler is maintained in the AEP repository, not this repository.

Kubernetes >=1.30 admission denies modelRisk changes except `cozyai-model-risk`
group or explicitly configured `modelRisk.writerUsers`. Bind namespaced AISystem
RBAC to the independent risk function separately. Grant GitOps only to a protected
risk repository service account. Inventory writers cannot clear or downgrade a
classification. The authenticated identity governance and protected review process
must establish that validator identities and report contents are authentic; a URL
is a reference, not a signature. Cluster administrators remain trusted.

## Ongoing monitoring

Add to an EvaluationSchedule in `tenant-<organization>-prod`:

```yaml
spec:
  interval: 60s
  monitoring:
    maxDrift: 0.10
    minQuality: 0.90
    maxFailureRate: 0.01
    maxAgeSeconds: 300
```

Use `monitoring` with the default `mode: canary`; it selects MRM monitoring
instead of rollback. The separate `mode: monitor` selects the agents safety
runner (garak/PyRIT); admission rejects combining it with MRM thresholds.

With monitoring set, the schedule targets any live weighted revision (including
100% production), not only a canary. Baseline/metric fields are optional and unused in this mode; canary mode still
requires them. `template.suite.kind:
monitoring` consumes a pinned S3 JSON suite:

```json
{"samples":[{"question":"Return yes or no: 2 is even","reference":"yes"}],"baselineDistribution":{"yes":1.0}}
```

Quality is exact normalized-whitespace-at-ends answer accuracy over all samples;
failure rate is failed requests / all samples; drift is total variation distance
between successful answer labels and the supplied baseline distribution. All
three metrics are in [0,1]. This is a deterministic categorical probe; it does not
claim to measure every type of model/input drift. Banks supply representative,
versioned suites and model-specific thresholds. No new model download is required.
Use enough samples for the desired statistical power (a 1% failure threshold
requires at least 100 samples for a single failure to be observable at that scale).

Equality is healthy. Missing, invalid, failed or expired evidence is unhealthy;
completed evidence remains usable while the next evaluation runs. Interval must
be >=60 s and <= evidence maximum age. A template change invalidates old evidence.
Status includes `MonitoringHealthy` and last evidence reference. Prometheus gauge
`cozyai_model_monitoring_alert{namespace,schedule}` is 1 on breach/unavailability.
Apply `config/observability/alerts.yaml` and configure the Alertmanager receiver.
Monitoring creates evidence and alerts; only the existing canary mode requests
rollback. It does not directly alter production weights.

## Exports

Build `go build -o /tmp/cozyai-enterprise ./cmd/cozyai-enterprise`. The CLI uses
kubeconfig/ServiceAccount RBAC; no anonymous report endpoint exists. Exports fail
on denied reads instead of silently claiming complete results.

```sh
cozyai-enterprise --namespace tenant-bank-prod --format sr11-7
cozyai-enterprise --namespace tenant-bank-prod --format nist-rmf
cozyai-enterprise --namespace tenant-bank-prod --format nydfs-access --key-admin-url https://ai.bank.example
cozyai-enterprise --namespace tenant-bank --organization bank --format sox-itgc \
  --from 2026-11-01T00:00:00Z --to 2026-12-01T00:00:00Z
```

SR 11-7 includes the full AISystem inventory, risk assessment, discovered model,
source/caller relationships and evaluations. NIST exports an explicit four-function
implementation mapping, not a claim that every AI 600-1 suggested action is fulfilled.
NYDFS access export resolves RoleBindings and all ClusterRoleBindings into subjects,
roles and verb/resource/resource-name rules. Aggregate ClusterRole rules are read
as materialized by Kubernetes. Groups require a contemporaneous IdP membership
snapshot; webhook authorizers and platform-specific access need their own source
exports. Declared APIKey rights are included. With `--key-admin-url` and
`COZYAI_KEY_ADMIN_TOKEN` (list permission only), runtime key rights are read from
the gateway admin API, including API-issued keys and revocation/expiry state.
No key material or hashes are exported. Without the URL, runtime key coverage is
explicitly marked incomplete. Empty allowedModels means every visible model. Access exports expose privileged identities;
store with the bank's audit access policy.

SOX reads paginated AEP ChangeRequests through the Kubernetes API, read-only, in
`tenant-<organization>`. It includes production changes created, approved or with a
status transition in [from,to), including requests created before the interval.
Evidence contains requester, operation, target, approvals with identities/times,
conditions, UID and resourceVersion. Desired data is SHA-256 hashed to avoid
exporting credentials. Retain source snapshots and the immutable audit stream:
a live CRD snapshot cannot reconstruct deleted records or earlier status versions.

## Audit retention

`auditRetention.years` defaults to 5; Helm rejects <5. ConfigMap
`cozyai-audit-retention` renders S3 Object Lock **COMPLIANCE** default retention.
Have the storage administrator apply this policy to the audit-forwarder's versioned
Object Lock bucket before enabling production audit. This chart does not silently
modify an external bucket. Existing records need separately verified retention;
WORM defaults affect new writes and do not retroactively protect older versions.
Ensure writers cannot override retention with a shorter per-object setting and
that lifecycle/replication/key retention preserve evidence for the full period.
The bank profile deliberately retains all audit records >=5 years; see the distinct
record categories in [NYDFS Part 500](https://www.dfs.ny.gov/system/files/documents/2023/10/rf_fs_2amend23NYCRR500_text_20231101.pdf).

Verify the actual sink without mutations (AWS environment credentials, read-only
`s3:GetBucketObjectLockConfiguration`; endpoint must use HTTPS):

```sh
COZYAI_AUDIT_S3_ENDPOINT=https://s3.bank.example cozyai-enterprise \
  --format audit-retention --audit-bucket bank-audit --retention-years 5
```

The verifier requires enabled COMPLIANCE and >=5 calendar years (days-based
policies use a conservative 366 days/year). Local spool retention is retry
buffering and is never presented as long-term audit retention. MFA, incident
notification and SOX approval enforcement remain identity/AEP responsibilities.

See [observability.md](observability.md) for K10 and [K scenarios](../tests/scenarios/k-bank.md)
for thresholds, CPU tests and the read-only live acceptance driver.

`TestBankControlsAPI` (`go test ./tests/e2e` with `KUBEBUILDER_ASSETS`) checks the
persisted validation condition and promotion consumer, monitoring boundaries and
expiry, discovered model relationships, RMF mapping and access grants against a
real Kubernetes API. It uses fixture evaluation scores and runs in MRM CI; local
runs without API binaries explicitly skip it. Actual inference and bank account
acceptance remain the responsibility of the installation scenario above.

In CI, `MRM_EVIDENCE_DIR` must be beneath the process temporary directory.
The API evidence writer uses `os.Root` to confine writes to that directory.
