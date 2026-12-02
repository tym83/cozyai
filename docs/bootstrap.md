# Workload bootstrap and GitOps tools

`internal/controller/bootstrap.Setup` runs in the leader-elected platform
controller. The provider enrolls each tenant using AI products with one ConfigMap
in the controller namespace (`cozy-ai` by default), named after the tenant and
labelled `ai.aenix.io/bootstrap=true`. Its `data.config.json` holds the configuration;
`bootstrap.tenants` in the platform chart renders these objects. Tenant users must
not have write access to this namespace. No configuration is stored in Postgres.

See [the minimal example](../examples/bootstrap/tenant.yaml) and the
[versioned contract and validation errors](contracts.md#versioned-workload-enrollment-bootstrapaienixiov1alpha1).
The parsed JSON payload must conform to
[bootstrap-enrollment.schema.json](bootstrap-enrollment.schema.json).
The platform chart carries all four pinned chart sources in `bootstrap.defaults`
and publishes them in `cozyai-bootstrap-defaults`. Enrollments written by Helm,
GitOps or AEP inherit them at reconciliation time. A Helm values entry only needs:

```yaml
bootstrap:
  tenants:
    tenant-aicust1:
      budgets: [{class: h100, nominal: 1, hard: 1}]
```

Direct ConfigMaps (including AEP's per-tier objects) need `apiVersion:
bootstrap.ai.aenix.io/v1alpha1` and `budgets` in `config.json`; tenant identity comes
from the ConfigMap name. Both examples carry `ai.aenix.io/managed-by: gitops`.
Global mirror changes belong in `bootstrap.defaults.charts`; an enrollment can
also override individual chart fields/values without copying other defaults.
The meter URL and Secret default to the platform meter ingress host and credentials
Secret. Configure these platform settings for the installation's public domain.

Apply enrollment before creating tenant workloads.
`ai.aenix.io/bootstrap-state=Ready` on the ConfigMap means all four remote releases
have current Ready conditions and quotas have been applied. Warning Events explain
pending bootstrap. Workload provisioning and AEP's `AIReady` step must wait for this
state and a matching `ai.aenix.io/bootstrap-observed-config` (the exact-input hash
defined in contracts.md) during initial enrollment and updates. AEP maps `Organization.spec.ai.tiers.<tier>.gpu`
to the same budgets, with nominal and hard equal to each class count; see
[the tier example](../examples/bootstrap/aep-tier.yaml). There is no separate
enterprise budget writer for the derived queue/quota objects.

## Installation and credentials

The resolver selects the ComputePlane kubeconfig first, then AEP's app-cluster
kubeconfig. There is no management-cluster fallback. Bootstrap creates four Flux
GitRepository/HelmRelease pairs **in the tenant namespace on management**, where
the selected kubeconfig Secret lives. Each HelmRelease specifies that Secret and
its `super-admin.svc` key. Helm target and storage namespace are
`cozy-ai-system` in the workload cluster. Flux source-controller and
helm-controller, including their CRDs, are prerequisites on management.
The kubeconfig remains inaccessible to tenant customers through platform APIs.

All chart inputs require a full Git commit, chart directory and chart version.
The platform defaults pin Kueue v0.21.0, agent-sandbox v1.0.12, Spegel v0.8.2 and
`charts/cozyai-meter-agent` 0.1.0 from the meter implementation (PR #4).
The upstream Git chart version can differ from the release version (Spegel's
source chart is 0.0.1); explicit image tags avoid its development default.
Override `bootstrap.defaults.charts` URLs/revisions and image values for disconnected mirrors.

Kueue uses API `kueue.x-k8s.io/v1beta2`. Its manager configuration is a YAML
string under `managerConfig.controllerManagerConfigYaml`, following the
[upstream chart](https://github.com/kubernetes-sigs/kueue/tree/v0.21.0/charts/kueue).
Only namespaces labelled `ai.aenix.io/managed=true` are managed, and unlabelled
jobs are not automatically queued. The system namespace is excluded. Jobs and
interruptible workloads must carry `kueue.x-k8s.io/queue-name: cozyai`.
On-demand pods remain direct creations subject to ResourceQuota.
Agent-sandbox's extensions and leader election are enabled, as required for
SandboxTemplate/Claim/WarmPool; see the
[upstream values](https://github.com/kubernetes-sigs/agent-sandbox/blob/v1.0.12/helm/values.yaml).
Spegel's containerd paths and mirror configuration must match the workload node
image; set those chart values in the provider ConfigMap.

The controller reads `hmacKey` (at least 32 bytes) from the provider's meter
credentials Secret named by `meterCredentialsSecret`. It generates a random
per-cluster token once in remote Secret `cozy-ai-system/cozyai-meter-agent`, key
`token`, and registers only its HMAC in management Secret `cozy-ai/meter-<tenant>`
with label `ai.aenix.io/meter-credential=true` and keys `cluster`, `tenant`,
`tokenHMAC`, matching PR #4. Reconciliation preserves the token; deleting the
remote Secret rotates it. HMAC-key changes update the registration. Agents use
only the public HTTPS `/internal/meter/v1/intervals` endpoint, never pod-network
addresses on management.

## One GPU budget

Each `budgets` item names a GPUClass, a `nominal` queue allocation and a `hard`
ceiling. `hard >= nominal`; a larger ceiling requires a `cohort` and allows
borrowing up to `hard - nominal`. The controller creates one shared ResourceFlavor per
class and placement constraints, a ClusterQueue scoped to this tenant's labelled namespace, and LocalQueue
`cozyai`. Flavors use the configured `nodeLabels` and GPUClass tolerations.
Shared immutable flavors remain after budget removal, allowing other cohort
members to continue borrowing; they may be garbage-collected when no queue refers
to them. Within-queue and cohort reclaim preemption select lower-priority workloads.
Workload controllers own priority, interruptible labels, SIGTERM handling and
preemption notifications; bootstrap does not execute or stop customer workloads.

ResourceQuota `cozyai-gpu` limits `requests.<device-plugin-resource>` to the same
`hard` ceiling, including both queued and on-demand pods. Known catalog resources
without an allocation are zero. Removed resources remain explicitly zero;
removing a quota key would otherwise remove the limit. The quota is written
before queue updates, including while Helm releases are unhealthy. Kubernetes
cannot atomically update two objects; retries converge, with the hard quota
remaining the admission ceiling throughout. Decreasing below current usage
blocks new pods and does not kill existing on-demand pods.

GPUClass's upstream-compatible schema is unchanged. Kubernetes ResourceQuota
cannot distinguish classes sharing one extended resource by node labels.
Bootstrap therefore rejects budgets for two such aliases instead of claiming
independent hard limits. Use distinct device-plugin resources for independently
budgeted classes. CPU-only tenants can use an empty budget list.

Deleting the enrollment ConfigMap revokes the meter credential, waits for Flux
uninstalls and removes its sources, remote token and GPU quota. Its finalizer
keeps deletion pending while remote uninstalls fail. It deliberately retains
namespaces and customer volumes; remove customer workloads before unenrollment.
Removing the enrollment label alone does not bypass this lifecycle.

## Export and GitOps writes

Build with `go build ./cmd/cozyai`, then:

```sh
cozyai export --kubeconfig ~/.kube/config -n tenant-aicust1 GPUPod training > training.yaml
cozyai export -n tenant-aicust1 models > models.yaml
```

The CLI discovers ai.aenix.io resources, accepts a kind or plural resource name,
and exports one object or a deterministically ordered multi-document list. It
honors kubeconfig/context and current namespace. It preserves spec, labels and
user annotations, removes status, server metadata, finalizers, owner references,
last-applied snapshots and controller runtime annotations. It never reads
Secrets. API-only key rows are exported by the gateway's key API, not this CLI.
Add `ai.aenix.io/managed-by: gitops` before applying exported objects from Git.

Public write paths reuse `internal/gitops.CheckWrite` on the **stored** object,
retain its resourceVersion for optimistic concurrency, and use `WriteConflict`
to return HTTP 409 with `error.code=managed_by_gitops`. This also prevents callers
from removing the marker in a replacement object. Use deletion UID/resourceVersion
preconditions after checking a stored object.

An optional TLS validating webhook adds the same rule to Kubernetes UPDATE and
DELETE, including status writes. Enable `controller.gitopsWebhook`, provide a
TLS Secret and CA bundle, and list the exact trusted usernames of Flux/Argo,
controller, meter and any approved change-service identities. There is no blanket
service-account exemption. Kubernetes admission responses carry code 409 and the
stable code in their Status message; public HTTP APIs use the helper for the
contract's JSON envelope. Trusted controllers must still use the helper when
acting on public API requests. The default is disabled until certificates and
trusted identities are configured. The CLI is read-only and needs no exemption.

## Validation boundary

Fake-client tests cover remote placement, repeated reconciliation, credential
persistence/HMAC, budget removal and revocation; rendering tests cover Kueue scope,
quota consistency, borrowing and source references. Rendered Kueue objects also
pass the pinned upstream OpenAPI/CEL schemas without unknown-field pruning. HTTP tests exercise export
through client-go discovery and both GitOps guard interfaces. Real Flux installs,
Kueue scheduling/preemption, Spegel/containerd integration and sandbox execution
require cluster CI; no cluster workload is launched by these unit tests.
