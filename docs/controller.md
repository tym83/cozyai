# Platform controller

`cmd/controller` runs the management-cluster controller-runtime manager with
leader election (`cozyai-controller`), health probes on 8081 and metrics on 8082.
Reconciler packages expose `Setup(manager, core.Options)` and register in the
single `setups` slice. APIKey reconciliation from the gateway component is
preserved and uses its database and pepper Secrets. Only the elected manager
reconciles objects. The database contains runtime state, never model or endpoint
configuration.

## Placement and ownership

Tenant Models and endpoints resolve their workload cluster through
`internal/workload`. A missing kubeconfig is an error, never permission to run
customer code in management. ClusterModels acquire files in the configured
provider namespace. Provider endpoints accept only approved safetensors
ClusterModels without remote code.

Provider workload reads use a direct client, so namespaced provider RBAC does
not require cluster-wide Job/Pod/Deployment informers.

Generated workloads use server-side apply with field manager
`cozyai-controller`. The controller owns replicas, including explicit zero.
Flux owns the source object's spec. This controller writes status/finalizers;
it does not expose a user configuration write API. APIKey writes retain the
gateway's GitOps 409 guard. Export and the shared admission guard belong to the
bootstrap component.

## Acquisition and approval

The downloader image contains `model-artifact`, ORAS, ModelScan, OpenSSF
model-signing, huggingface-hub and boto3. CI builds the image without fetching
model weights. Configure `--downloader-image` with an immutable digest.

Sources are a pinned Hugging Face commit, an S3 prefix or an OCI digest.
`--hf-endpoint` redirects HF requests to a mirror. Source credentials are read
only in the owning tenant and only the required keys are projected into its
workload namespace. OCI authentication uses a mounted Docker config. Destination
credentials use the separately provisioned `--model-bucket-secret`, containing
`AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY`.

Chat templates in tokenizer configuration or Jinja files are parsed without
rendering. Imports, private/dynamic lookups and unsupported calls/filters are
rejected before scanning and upload.

The pipeline builds a canonical sorted manifest of relative paths, sizes and
SHA-256 hashes. It rejects symlinks, special files and traversal. The manifest's
SHA-256 is the Model digest. ModelScan and the format allow-list precede upload;
required signing checks bind the expected signer identity and issuer. Successful
artifacts are stored under `models/sha256/<digest>/` in `--model-bucket`, with
`weights/`, `manifest.json` and CycloneDX 1.6 `bom.json`.

Python files require a current ModelApproval with the exact discovered digest
and `trustRemoteCode: true`. The first Job reports a policy-checked pending
digest without uploading the artifact. The controller publishes that digest and
recreates the Job only after a matching approval. The second Job downloads again
and independently compares the complete manifest digest before permitting code.
Acquisition never imports downloaded Python. Changed bytes require new approval.
ClusterModels never enter this exception path.

The controller accepts successful results only from a Pod owned by the expected
Job, validates the strict result schema and bucket paths, and writes Downloaded,
Scanned, Verified, Approved and Ready conditions. An optional
`--auto-approve-tenant-models` policy creates ModelApproval objects only for scanned,
tenant-owned artifacts without executable code. Approval expiry/deletion is
rechecked at serving time; stale Model status cannot grant permission.

## Serving and activation

The inference package renders one Deployment and Service per revision. CPU and
GPU vLLM images are selected independently; Triton has its own image. Every
runtime image must be digest-pinned. LoRA artifacts have separate verified init
containers. Weight sync anchors the fetched manifest to the approved digest,
checks all file bytes and rejects extra files before the engine starts. Downloads
are staged and renamed only after verification, allowing init-container retries.
Runtime containers do not receive bucket credentials or service-account tokens.

The controller watches activation Leases in the platform namespace, verifies the
activation label and endpoint annotation, and admits the workload through meter
before scaling from zero. It consumes shared Valkey `last`, `inflight` and
`draining` keys from `docs/contracts.md`. With `targetInFlight` set, shared in-flight counts scale each revision up to
`maxReplicas`; extra replicas remain until the coordinated idle drain so an
in-flight request is not killed by opportunistic downscaling. Status replica
counts are the sum across revisions. Idle shutdown requires two observations
separated by a drain interval, uses Valkey time and cancels when activity returns.
Missing counters or Valkey errors do not authorize idle shutdown. Explicit or
billing suspension remains effective during a Valkey outage.

Approval revocation scales revisions to zero and removes their advertised URLs.
Image pull, model-load, scheduling and quota failures have distinct status
reasons. Removed revisions and their Services/ServiceMonitors are pruned.

NetworkPolicy starts with deny-all egress and permits the gateway's pod and
namespace selector on the serving port. Set explicit bucket CIDRs/port and DNS
namespace for init downloads. All-internet CIDRs are refused. Optional
ServiceMonitors require the monitoring CRD and an explicit monitoring namespace.
A dedicated metrics-only proxy on port 8085 serves `/metrics`; monitoring peers
cannot reach the engine inference port. Disabling ServiceMonitors removes their
objects and monitoring ingress permission.

## Workload HTTPS routing

For tenant endpoints the controller creates one HTTPS Ingress per revision at
`<revision-service>.<tenant-namespace>.<controller.domain>`. Configure workload
DNS, an ingress controller and cert-manager ClusterIssuer before activation.
The defaults select ingress-nginx and letsencrypt-prod; the ingress controller
must have the standard ingress-nginx controller labels in the configured
namespace. TLS certificates are per host. No workload pod-network route from
management is required.

The Ingress targets a small authenticated proxy in the serving pod on port 8084;
the serving port is not open to the ingress controller. A random endpoint token
is held in `cozyai-backend-<endpointUID>` Secrets in the platform and workload
namespaces. The gateway reads only the management copy, requires HTTPS, and
attaches the token to upstream requests. The proxy strips it before forwarding
to the engine and reads the mounted token on every request to support rotation.
Controller reconciliation propagates management token changes. Finalization
removes both copies. Per-endpoint Roles grant only GET of the corresponding Secret. Gateway permissions
do not include workload kubeconfigs.

`controller.runtimeImages.backendProxy` uses the controller image with
`--backend-proxy`; it must be digest-pinned. Provider endpoints use the direct
management-cluster Service protected by gateway pod/namespace selectors.

## Deployment validation

GPU loading and real workload ingress connectivity require deployment validation;
unit tests exercise rendering and the authenticated streaming proxy. Artifact
weights currently use a per-pod emptyDir; node-local NVMe cache placement and
hardware cold-start measurements from DESIGN 3.3 are separate infrastructure
integration work. No models are downloaded and no workload cluster is modified
by the unit tests.

Dynamo and KServe are explicit adapter stubs: choosing them reports Failed with
reason ModelLoad and an adapter-not-installed message. They never silently use
vLLM. This is the first-version backend boundary described in DESIGN 3.5.

For runtime updates, resolve the candidate upstream release's manifest digest,
change `controller.runtimeImages`, run the controller/rendering/Helm checks and
validate a model rollout before promoting the values. Preserve the previous
values for rollback. Security fixes use the same path; pinned images do not
update themselves. Image publication uses the `images` workflow and signs the
published manifest digest with keyless cosign.

## Validation

Run lightweight checks locally:

```sh
GOFLAGS=-p=2 nice -n 10 go test ./internal/controller/... ./internal/modelartifact ./internal/inferenceproxy ./internal/gateway/... ./cmd/controller
GOFLAGS=-p=2 nice -n 10 go vet ./internal/controller/... ./internal/modelartifact ./internal/inferenceproxy ./internal/gateway/... ./cmd/controller
python3 -m pip install -r images/downloader/requirements-test.txt
python3 -m unittest discover -s images/downloader -v
helm lint --strict charts/cozyai-platform
```

Fake-client tests cover placement, approval isolation, rendering, activation,
revocation and suspension. The fake client's NetworkPolicy SSA limitation is
isolated to its persistence interceptor; Deployment and Service use fake SSA.
Miniredis tests execute the actual drain Lua script. These tests do not substitute
for GPU model loading or real cross-cluster networking tests. Docker image builds
and repository-wide checks run in GitHub Actions.

## Artifact layout

GGUF bundles contain a single `model.gguf` plus local tokenizer configuration;
vLLM receives that file and the local tokenizer directory. Safetensors bundles
use the usual Hugging Face directory layout. Unsafe pickle files are rejected,
including when Python remote code is approved.

For Triton, package a complete model repository with `<name>/config.pbtxt` and
`<name>/<version>/` weights. ONNX uses `.onnx`; XGBoost uses `xgboost.json` or
UBJSON; sklearn tree models must be exported to `checkpoint.tl` with Treelite.
Non-tree sklearn models can be exported to ONNX and declared as `format: onnx`.
The controller does not run pickle conversion. Configure CPU instances in the
repository's config when using CPU compute. See the upstream
[FIL model formats](https://github.com/triton-inference-server/fil_backend/blob/main/docs/model_support.md)
and [repository configuration](https://docs.nvidia.com/deeplearning/triton-inference-server/user-guide/docs/fil_backend/docs/model_config.html).

The `images` workflow's `runtime-audit` dispatch scans the exact vLLM GPU/CPU and
Triton values with a pinned Grype version and uploads per-runtime JSON vulnerability
inventories for 90 days. Run it when changing runtime digests and periodically
as vulnerability databases change. The job fails on scanner errors; reported
upstream CVEs remain visible in the inventory and are not suppressed or treated
as an assertion that the upstream image is vulnerability-free.
The leader-elected manager registers component packages through their
`Setup(ctrl.Manager, core.Options)` entry points. Customer workloads are resolved
through the tenant workload-cluster resolver.

For interactive Pods, the template catalog, workload exposure, storage attachment,
admission and stop/start behavior, see [GPUPod controller](gpupod.md).
