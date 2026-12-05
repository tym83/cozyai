# Training, NVIDIA NIM and GPU sharing

`AITrainingJob` is a namespaced management API. `training.Setup(mgr, core.Options)`
resolves the tenant's workload cluster without a management fallback, checks meter
admission for the entire gang and creates a namespaced Kubeflow `TrainingRuntime`
and `TrainJob`. Trainer creates the JobSet. Customer code never runs in `cozy-ai`.

## Compatibility and installation

The renderer is validated offline against upstream **Trainer 2.4.0** CRDs
(`trainer.kubeflow.org/v1alpha1`). Install Trainer, its compatible JobSet release,
and Kueue **0.20** in the workload cluster using the operator's GitOps bootstrap.
Enable Kueue's `trainer.kubeflow.org/trainjob` integration and TopologyAwareScheduling;
create LocalQueue `cozyai` backed by a ClusterQueue with GPU, CPU, memory and RDMA
quotas from the tenant's budget. Do not use both Trainer workload-aware scheduling
and Kueue for the same job. Keep dependency CRDs/controllers available until all
training finalizers have been released. This feature does not install GPU drivers
or repartition a live device.

Trainer API reference: https://trainer.kubeflow.org/en/latest/operator-guides/runtime.html
Kueue topology: https://kueue.sigs.k8s.io/docs/concepts/topology/
The pinned CRDs in `internal/controller/training/testdata` retain upstream licenses.

The controller workload credential needs CRUD on namespaced `trainjobs` and
`trainingruntimes`, read on ConfigMaps/Secrets/Pods, and apply/delete on
NetworkPolicies/namespaces. Tenant management RBAC includes `AITrainingJob`;
tenants must not edit generated runtimes, jobs or their metering labels directly.

## Declare a job

```yaml
apiVersion: ai.aenix.io/v1alpha1
kind: AITrainingJob
metadata:
  name: risk-lora
  namespace: tenant-bank-nonprod
  annotations:
    ai.aenix.io/managed-by: gitops
spec:
  task:
    image: registry.bank/cozyai-training@sha256:REPLACE_WITH_BUILT_DIGEST
    configMap: risk-lora-v1
    method: lora # or full
    nodes: 2
    nodeResources: {cpu: "8", memory: 64Gi}
    scratchSize: 200Gi
    gpu: {class: h100, count: 2}
    checkpoint:
      endpoint: https://objects.bank.example
      bucket: training
      secret: training-store
      saveSteps: 100
    fabric:
      topologyKey: ai.aenix.io/rdma-block
      resourceName: rdma/rdma_shared_device_a
      hca: mlx5_0
      interface: net1
      networkAttachment: roce
      gidIndex: 3
```

Per-node CPU/memory requests can be set with `nodeResources`; memory is also
a hard limit. Defaults are 1 CPU and 4Gi RAM. `scratchSize` defaults to 20Gi,
sets the local workspace limit and reserves matching ephemeral storage. Budget
admission multiplies the same CPU/RAM/GPU vector by node count. Reserve sufficient
RAM for the shared-memory volume as well as model/trainer processes.

Task fields are immutable. Create a new job for new inputs/configuration; only
`spec.suspended` is mutable. ConfigMap `risk-lora-v1` must exist in the workload
namespace, be immutable, and contain `train.yaml`. The S3 Secret in that namespace
contains `AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY`; use External Secrets,
least-privilege bucket policies, TLS and encryption/retention under the bank's KMS.
No Secret material is copied into status or across clusters.

The runtime image is built from `Dockerfile.training` (pinned LLaMA-Factory 0.9.4,
DDP, Linux amd64). Build in CI, scan/sign and mirror before pinning its resulting
digest. Override `TRAINING_BASE` with an approved compatible digest in a closed
network. No model weights are included. The build validates runtime imports.

Example `train.yaml`:

```yaml
stage: sft
do_train: true
dataset: risk
# data manifest includes dataset_info.json and the files it references.
template: llama3
per_device_train_batch_size: 1
gradient_accumulation_steps: 8
learning_rate: 0.0001
num_train_epochs: 1
bf16: true
cozyai_inputs:
  model:
    prefix: inputs/base-model
    manifest: inputs/base-model/manifest.json
    sha256: REPLACE_WITH_MANIFEST_SHA256
  data:
    prefix: inputs/risk-v1
    manifest: inputs/risk-v1/manifest.json
    sha256: REPLACE_WITH_MANIFEST_SHA256
```

Each input manifest is `{"files":{"relative/path":{"sha256":"<hex>","size":123}}}`;
its files live at `<prefix>/objects/<sha256>` in the configured checkpoint bucket.
The immutable ConfigMap pins the manifest digest. The runtime verifies all file
hashes, streams large files, disallows traversal/symlinks and restores into local
scratch. Model/data paths, method, checkpoint interval and safe runtime options
are controller/runtime-owned. Disable remote code; only supply scanned safetensors
base models. Dataset privacy review and output model approval remain part of the
catalog/change workflow, not automatic approval by the training runtime.

## Scheduling, RDMA and recovery

TrainJobs are created suspended and labeled for `cozyai`. **Kueue owns suspend**
after creation: reconciles neither force admission nor continually re-suspend
admitted jobs. This create-only field ownership is the explicit exception to SSA
for derived object configuration. Immutable task changes require a new parent.
The controller retains terminal status and does not retrain a completed job after
a remote object disappears. Placement is recorded before remote side effects;
changing ComputePlane during a job requires restoring original placement first.

For RDMA, provision a matching device plugin resource, GPUDirect-capable drivers,
NIC devices and IB/RoCE fabric. The requested TAS key must be a level of the
ResourceFlavor's Topology (`contrib/nvidia/topology.yaml`). Requests for one block
are required, not a scheduling preference. Runtime sets exact NCCL HCA/interface,
GID, `NCCL_IB_DISABLE=0`, `NCCL_NET=IB` (fail rather than silently fall back to
sockets) and `NCCL_NET_GDR_LEVEL=SYS`. For RoCE/SR-IOV, optional
`networkAttachment` selects a pre-provisioned Multus NAD in the same workload
namespace and requests the exact interface name. Cross-namespace NAD references
are not supported. Without fabric, it explicitly
sets `NCCL_IB_DISABLE=1`. No privileged container, host network or hostPath is added.
NIC configuration, memlock prerequisites and secondary-network isolation belong
to the workload operator; verify with the hardware probe before production.

NetworkPolicy permits only the job gang, cluster DNS and the configured object-store
CIDRs/port (`core.Options.ModelBucketCIDRs/ModelBucketPort`). Configure those ranges
for the checkpoint/input store as well. No unrestricted Internet egress. Enforce
secondary RDMA network isolation separately; standard NetworkPolicy covers the
primary pod network. Empty object-store ranges fail closed.

`on_save` gathers all-rank RNG files, uploads model/optimizer/scheduler state and
commits `latest.json` only after every content-addressed file is durable. Prefix is
`<tenant namespace>/<AITrainingJob UID>`. Interrupted uploads cannot expose partial
checkpoints. Every node restores and verifies the committed checkpoint before DDP.
A failed read, authentication error or checksum mismatch fails the run instead of
silently restarting at step zero. RPO is at most `saveSteps` steps after the last
successful commit; long/outstanding uploads are excluded from committed progress.
S3 versioning and retention protect against malicious writers or operator deletion.

Kueue preemption stops/restarts the same TrainJob. User or usage-policy suspension
deletes the TrainJob and waits for descendant pods (including meter finalizers);
resume creates a new queue entry with the same checkpoint prefix. Explicit delete
removes the runtime/network policy after pods disappear and retains S3 checkpoints
for audit. Garbage-collect them with the bank's bucket lifecycle policy.
DDP LoRA/full are supported; sharded FSDP/DeepSpeed checkpoints are rejected.

## NIM through the ordinary endpoint path

Set `InferenceEndpoint.spec.backend: nim` and:

```yaml
nim:
  image: registry.bank/nim@sha256:REPLACE_WITH_DIGEST
  profile: REPLACE_WITH_64_HEX_PROFILE_ID
  ngcSecretRef: {name: ngc, key: token}
  imagePullSecret: ngc-pull
```

NIM requires GPU and approved safetensors catalog revisions, exact profile IDs and
an NGC-compatible image. NGC credentials and Docker pull Secret must exist in the
workload namespace. Common approval/revocation, revisions, gateway HTTPS relay,
network policy, idle activation, meter admission and billing labels are reused.
NIM receives verified `/models/base`, `NIM_MODEL_PROFILE`, `NIM_SERVED_MODEL_NAME`,
Secret-backed `NGC_API_KEY`, writable cache and `/v1/health/ready` probe. It cannot
download alternate weights or execute remote model code. Profiles requiring
prebuilt engines must have their approved artifacts in the catalog/mirror.
NIM images/licenses are supplied by the bank; they are not redistributed here.
Runtime compatibility reference:
https://docs.nvidia.com/nim/large-language-models/reference/environment-variables

## GPU classes and dashboards

`contrib/nvidia/gpuclasses.yaml` declares MIG and time-slicing offers. MIG's resource
must match `nvidia.com/mig-<profile>`; time-slicing must use `nvidia.com/gpu.shared`
and `sharingReplicas` 2–64. Device plugin configuration examples are alongside it;
set `renameByDefault` and `failRequestsGreaterThanOne`. A pod can request one shared
unit only. MIG/time-slicing are container-only additions to the upstream GPUClass
shim; preserve them when migrating to the upstream API rather than dropping fields.
The bootstrap GPUClass reconciler remains responsible for budgets/ResourceFlavors.

Metering charges allocated class units, not utilization percentages. MIG slices
and time-slicing shares have their own RateCard prices. RDMA devices are never
counted as GPUs. Training uses the existing `gpu-pod` product with template
`llama-factory` version `1`; NIM uses `inference-endpoint`.

Import `monitoring/grafana/gpu-tenants.json`. Configure kube-state-metrics allowlist
for pod labels `ai.aenix.io/tenant`, `managed`, `gpu-class`; scrape DCGM exporter
with Kubernetes mapping and <=30-second intervals. Enable the
`DCGM_FI_PROF_GR_ENGINE_ACTIVE` collector for MIG: legacy device GPU_UTIL is
not available for every MIG configuration. Missing samples remain absent, never
converted to zero utilization. Dedicated/MIG utilization and
15-minute idle fraction join by namespace/pod; allocations are separate panels.
Use a workload-local or tenant-enforcing Prometheus datasource: Grafana variables
are filters, not access controls. Do not combine clusters without adding cluster
identity to both scrape labels and joins.

DCGM cannot reliably associate time-slicing utilization with individual containers:
https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/24.3.0/gpu-sharing.html
The dashboard explicitly shows physical node utilization separately from tenant
allocation. Never bill a tenant using fabricated per-share utilization. Shared GPU
memory has no tenant isolation; use one trust domain per shared pool.

## Acceptance

Run `tests/e2e/k-training-render.sh` locally/CI. K12–K14 numeric criteria and hardware
checks are in `tests/scenarios/k-bank.md`. For the fake-GPU stand use the digest of
`Dockerfile.training-smoke`, an immutable ConfigMap (any nonempty `train.yaml`), an
S3 Secret and a 2-node job without fabric (`nodeResources: {cpu: "1", memory: 2Gi}`,
`scratchSize: 2Gi` for the small stand). Run `k12-training.py` with explicit
management/workload contexts; it tests user suspension and Kueue Workload
deactivation/eviction/re-admission, restores active state and writes JSON evidence. Real preemption is tested with a competing priority workload in a
dedicated queue, not by mutating another tenant's quota. `k13-nim.py` requires a
licensed, already approved endpoint; `k14-metrics.py` checks allocation series.
Fake GPUs prove control-plane behavior only. Physical RDMA, MIG isolation, NIM CUDA
execution and training convergence must pass the hardware probe before GA.
