# Metering, limits and prepaid

The meter runs in the management cluster. One elected leader evaluates policies,
settles usage and reconciles daily; every replica accepts authenticated ingest and
billing requests. Agents run inside workload clusters and send through public HTTPS
only. No customer workloads run on the management cluster.

## State table

| Resource | Start | Checkpoint | End | Price |
|---|---|---|---|---|
| GPU pod / worker / endpoint | First running container; pod start with `billPull` | 60s by default | Termination, deletion or last lost-node heartbeat | GPU or CPU, including idle workers and CrashLoop gaps |
| Sandbox | Controller-provided claim issuance timestamp | Same | Deletion | Active sandbox rate |
| Warm sandbox | Running container | Same | Deletion | Warm sandbox rate |
| GPU VMI | Running phase timestamp | Same | Terminal phase/deletion | GPU rate |
| Warm ComputePlane node | Node lifetime | Same | Deletion or node loss | Reserve rate |
| Labelled PVC | Creation | Same | Deletion | Storage rate; unaffected by suspension |
| Tokens | Gateway request | None | Gateway event | Model input/output/cache price; failed requests cost zero |

Controller labels are mandatory: `ai.aenix.io/managed=true`,
`ai.aenix.io/billable=true`, `ai.aenix.io/tenant`, `ai.aenix.io/product`.
Sandbox pods require annotation `ai.aenix.io/issued-at` (RFC3339 with milliseconds)
when assigned to a customer. Warm sandbox intervals carry a `/warm` ID suffix;
a warm-to-active transition closes reserve billing at issuance before opening
the active interval. Missing issuance evidence is reported as an observation error.

GPU workloads additionally specify `ai.aenix.io/gpu-class`; the agent reads GPU
counts from container limits. Capacity is `ai.aenix.io/capacity-class`.
Warm nodes carry `ai.aenix.io/warm=true` and tenant/GPU-class labels.
`ai.aenix.io/billing-mode=node` on the pod or its node excludes pod billing.
VMI detection is optional: a cluster without the KubeVirt API continues normally.

The local spool is an atomic JSON snapshot on a retained PVC. File fsync, rename
and directory fsync precede transport. A corrupt spool fails startup; a write error
stops progress instead of releasing finalizers. Run one StatefulSet replica per
cluster and preserve its PVC across replacement. A leader lease prevents two
active agents in the cluster; it does not replicate the PVC to another cluster.
Back up the volume and monitor storage capacity. The spool currently retains
acknowledged records; size it for retained workload history.

Pod interval IDs are UID/restart-count, with monotonically increasing sequences.
The meter ignores stale updates and never reopens a closed interval. Duplicate
sends after crash or acknowledgement loss are safe. Finalizers are removed only
after all closing states are acknowledged. After ten minutes with pending delivery,
the agent durably marks `endSource=reconciled-later`, increments
`cozyai_meter_agent_finalizer_releases_total` and releases the finalizer. The pending
close survives on disk and is retried after recovery. Forced finalizer removal by
an administrator can bypass this protection.

## Money and periods

Arithmetic uses rational numbers and decimal strings; Postgres stores numeric(24,9).
Every millisecond is charged using the RateCard version effective at that instant;
a version boundary splits the calculation. Each checkpoint prices the entire
prefix, rounds once, and subtracts the previous rounded prefix. Charging progress
and its ledger entry commit in one transaction with an optimistic progress check.
No repeated charge is possible after leader replacement.

The balance API accepts positive topups/refunds and signed adjustments with a
caller-supplied idempotency key. Reuse with different content returns 409. Credit
limits are projected exclusively from UsagePolicy. New prepaid workloads require
`minStartBalance`, defaulting to one hour of their configuration. Admission includes
open projected consumption and confirmed unsettled intervals. There is no atomic
reservation of funds across concurrent workload admissions; the enforcement loop
is the final limit on overspend.

Closed reports are stored as immutable snapshots. Usage arriving after closing
produces an adjustment in the current ledger; it does not change the frozen report.
The ledger is authoritative for credits and adjustments; the report is a priced
resource breakdown. Partial-period queries split interval lifetimes at query bounds.

## Enforcement and recovery

| State | New work | Existing work | Exit |
|---|---|---|---|
| OK | Allowed subject to minimum balance | Runs | Threshold crossed |
| Warning | Allowed | Runs; Kubernetes transition Event | Below budget / replenished balance |
| Blocked | Denied by admission/store | Continues | Threshold plus hysteresis |
| Suspended | Denied first | Controller stop annotation | Replenishment plus hysteresis |

For suspension the controller must implement DESIGN §9.5: GPUPod deletion with PVC
retention; serverless drain with queue retention and timeout; sandbox deletion with
notification and no restoration; inference scale to zero; graceful VM shutdown with
forced timeout. On resume it restores workload eligibility before reopening admission.
Meter never edits user-owned `spec.suspended`, including on GitOps objects. It
reports `Enforced=False/WorkloadsStopping` until controller acknowledgements arrive.
The meter chart can enable the fail-closed TLS ValidatingWebhook using cert-manager.
Controllers and APIs still call `/internal/v1/admission` before a wake or scale-up.

The loop defaults to ten seconds. Its operational target is suspension within 60
seconds, including API, database and controller drain latency. Overspend is bounded
by `burn_per_second * (evaluation_delay + stop_delay)` plus in-flight token requests
and undispatched gateway journal events. Export, settlement and daily reconciliation run in separate leader-owned loops
and cannot delay the enforcement timer. Each enforcement pass has a 20s deadline. This is a latency target, not a
hard real-time guarantee under API/DB outage.

## Reconciliation and error budget

`LifetimeSource` is the adapter boundary. Tests inject independently specified
lifetimes. The deployed adapter uses kubelet `Started` and `Killing` Events watched
through the workload API server, transmitted in the agent journal. It does not
compare intervals against periodic Prometheus samples. Missing evidence is reported
and alerts; an empty/missing event history is never represented as measured accuracy.
Kubernetes Events are lossy and have limited retention, so a durable audit/kubelet
adapter is required to certify a production accuracy SLO.

For each object, compare the summed interval duration to the independent lifetime.
Absolute errors are summed **before** division, so early and late ends cannot cancel:

`drift_percent = 100 * sum(abs(metered_seconds - reference_seconds)) / sum(reference_seconds)`.

Shared capacity alerts above 0.5%; dedicated above 0.1%. Missing evidence alerts
separately. A 1s boundary uncertainty consumes 0.5% of a 200s workload and 0.1% of a
1000s workload. Two independently uncertain boundaries require twice that duration.
For short jobs millisecond observations are necessary; clock error remains additive.
Maintain chrony skew below 100ms. A two-second skew is injected by tests and must
show up as drift or a clamped negative lifetime, never negative billing.

Metrics: `cozyai_meter_reconciliation_drift_percent{cluster,capacity}`,
`cozyai_meter_reconciliation_missing_evidence`,
`cozyai_meter_enforcement_errors_total`,
`cozyai_meter_agent_pending_intervals`,
`cozyai_meter_agent_future_heartbeat_seconds`, and the finalizer-release counter.
Alert on any finalizer release, missing evidence, drift over the respective budget,
future heartbeat over 0.1s, or persistent enforcement failures.

## Exports and external consumers

CloudEvents use the public usage schema. REST returns batches with a durable
watermark; an optional HTTPS sink receives structured events with stable IDs.
Delivery is at least once; a sink must upsert interval states by ID/sequence, not add
every checkpoint as another charge. Only acknowledge a batch after committing it.
Export has a 60s visibility lag; database transactions must finish within that lag.

The UsageReport view follows the actual `billing.aenix.io/v1alpha1` envelope and
`query`/`report.consumers[].consumptions[]` shape in aenix-org/billing-distro and
cozystack-whmcs-plugin. It emits an `AICharge` consumption whose decimal quantity is
the already-rated monetary amount, with currency/RateCard metadata. Configure a
unit price of one in the external billing adapter and do not re-rate it as GPU hours.
The upstream WHMCS resource catalogue may need an AICharge extension; this PR does
not modify those read-only upstream repositories or claim an installed WHMCS adapter.

The AEP feed matches `internal/cost.Row`: organization, tier, project, service,
resourceId, resourceName, category, currency, rateCard, unallocated, tags and numeric
cost. Decimal JSON numbers preserve precision until AEP's float64 decoder. AEP's
current collector has no HTTP ingest endpoint; consuming this feed requires an AEP
collector adapter. This PR does not write directly to AEP-owned database tables.

Per-pod versus node billing is mutually exclusive inside the agent. Preventing
upstream billing-distro from charging the same ComputePlane GPU requires its
collector to honor the platform's billing-mode labels; this is an external
integration dependency, not something an interval exporter can guarantee alone.

## Deployment and validation

Install management credentials before enabling the meter Deployment. Register
per-cluster token HMAC Secrets as described in contracts.md, then install
`charts/cozyai-meter-agent` into that workload cluster's `cozy-ai-system` namespace.
Enable only the exact public ingest ingress path. All internal admission and billing
routes remain separate. Enable the TLS webhook only after its issuer is ready.
Use CNPG with a synchronous replica: acknowledgement means a committed transaction;
async Postgres failover can otherwise lose an acknowledged close.

Unit tests use fake Kubernetes clients and httptest. The same accounting scenario
runs against Postgres when `COZYAI_TEST_PG_DSN` is set; CI provides Postgres 17 and
runs every `Postgres` test. Tests cover duplicates, outage with deletion, agent
restart, node loss, clock skew, finalizer timeout, RateCard transition, exact prefix
charging, immutable close/late adjustment, topup conflicts, GitOps-safe annotations,
admission and suspend/resume hysteresis. No model, Docker or local cluster is needed.

Integration boundaries still require the controller/scaler and workload provisioning
components: product-specific physical stop/resume, VM policy projection, sandbox
issuance/pool transition timestamps, and exclusion in upstream hourly billing.
Issuance annotations must be provided by the sandbox controller. These must be verified in D1–D9/J1 stand scenarios before a
production release; unit tests alone do not establish the monthly accuracy SLO.

Reference contracts inspected for export compatibility:

- [billing-distro API reference](https://github.com/aenix-org/billing-distro/blob/main/APIRef.asciidoc)
- [WHMCS UsageApi](https://github.com/aenix-org/cozystack-whmcs-plugin/blob/main/src/Kube/UsageApi.php)
- [WHMCS PriceBook](https://github.com/aenix-org/cozystack-whmcs-plugin/blob/main/src/Billing/PriceBook.php)
- AEP latest `origin/main`: `internal/cost/ledger.go` (`Row`) and
  `internal/cost/store.go` (`SaveHour`).

WHMCS PriceBook looks up arbitrary resource-type strings, so `AICharge` can be
priced at one using the normal price configuration. Its generic resource display
labels the unit as hours; correct currency-unit presentation still needs an adapter.
