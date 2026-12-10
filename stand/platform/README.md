# Platform GitOps bootstrap

Fetch main and wait for its `images` workflow, then run:

```sh
stand/deploy.sh origin/main
```

The script pins Flux's GitRepository and platform image tags to the resolved
commit (`sha-<40 hex>`). For a chart-only correction, an explicitly set
`COZYAI_IMAGE_REVISION` may reuse a previously built immutable image revision;
the deployment output records the revisions. `COZYAI_CONTROLLER_REVISION` can
select a separately built controller fix while retaining the other immutable
component images; it defaults to `COZYAI_IMAGE_REVISION`. The default keeps them identical. Controller digest overrides are cleared so an upstream
chart default cannot silently override the selected revision. It applies the
HelmRelease, waits for the certificate and exact Deployment revisions, and runs
strict public HTTPS and root-ingress-to-Pod health checks. A response must identify
the expected component; generic 200 or an unrelated backend cannot pass.
All manifests and helper scripts are read from a temporary archive of the selected
commit. An immutable `stand-<SHA>` tag keeps Flux source available after rebases.
The release is suspended while source and image values change; any previous Helm
action must finish before the update starts.

The stand enables gateway (three replicas), meter, serverless and the merged
model controller, shared SSH/browser access and Sandbox API. Serving
images, downloader and backend proxy are pinned by digest. Controller settings
name the Cozystack model bucket and its explicit S3 egress destination. Provider
models are safe ClusterModels; customer code runs only in customer ComputePlanes.

`secrets.sh` reads existing Postgres, Valkey and model-bucket credentials and
creates destination Secrets once. Existing peppers are retained. Secret values
travel only through process memory/stdin, never argv, logs or committed files.
Bucket credentials are projected into the provider acquisition namespace and the
two customer workload namespaces. Serving containers do not mount these credentials.
Never enable shell tracing. Postgres uses TLS (`sslmode=require`); CA verification
is not configured yet.

The chart owns platform CRDs and RBAC. Direct namespaced operations are confined
to `cozy-ai`, `tenant-aiprov`, `tenant-aicust1` and `tenant-aicust2`, plus the two
customer ComputePlanes. The lead-authorized exception is the narrowly scoped
root-ingress CiliumClusterwideNetworkPolicy and read/exec reachability probes from
root ingress controller Pods. No other tenant is inspected or modified.

Health paths expose only `/healthz/<component>`, not metrics. Public billing paths
route to meter port 8080 with TokenReview authentication. The only public internal
meter path is `/internal/meter/v1/intervals`. Serverless worker paths use public
HTTPS and per-endpoint worker credentials.

## Safe model approvals

Flux reconciles `tests/e2e/fixtures/`. Model downloads and scans execute in-cluster.
After the controller reports successful scans, generate reviewable approvals:

```sh
python3 stand/platform/model-approvals.py --output tests/e2e/fixtures/approvals.json
```

The generator verifies the exact locked HF sources, safetensors, no executable
code and scanned digest. Add the generated file to the fixture Kustomization,
review and commit it; Flux then applies the approvals. Approvals expire after one
day and bind an exact digest. Failed scans are never automatically approved.
Workload HTTPS routes and their certificates must also be ready before customer
model requests can pass. See `tests/e2e/README.md` for evidence and remaining
external integration requirements.

## Independent workload audit

`deploy.sh` runs `audit.py` for the two customer namespaces. It configures
the existing ComputePlane Flux chart values, preserving unrelated flags, mounts,
volumes and post-renderers. Values also reach the chart's OIDC cleanup hook, which
otherwise resets flags applied only through a post-renderer. The CRD validates
the patch before the release changes. The control plane rolls its two replicas.

The mounted policy records ResponseComplete create/update/patch/delete responses
for Pods, Nodes and VMIs, including status. Secrets, exec streams and other
resources are excluded. API-server stdout is the independent source used by
D2/D3; only extracted lifetimes and audit IDs enter acceptance artifacts.
Existing conflicting audit settings stop deployment instead of being overwritten.
Log retention and full closed-day coverage must be verified before D3 can pass;
enabling audit does not manufacture historical evidence.

## Pod access

The stand publishes SSH on `157.180.61.253:32402` through the shared NodePort
service and browser access on `pods.workshop.aenix.io` with a per-name certificate.
SSH tests verify the persisted host key. Raw TCP forwarding is disabled on this
stand; it requires separately provisioned TCP-domain TLS and is not claimed tested.

`workload-capacity.yaml` owns only the two ComputePlanes' GPU worker memory
setting (12Gi per worker). The original 6Gi workers cannot schedule a 4Gi GPUPod
alongside their system services. CPU, disk, replicas and roles remain with the
existing stand configuration. Applying this setting may roll the worker VMs.

The CPU fixture runtime uses `--vllm-cpu-kv-cache-gib=1`. Automatic cache sizing
in the pinned vLLM image overestimated remaining cgroup memory after compiler and
API-server allocation (4.75Gi requested with only 3.25Gi available in an 8Gi Pod).
The controller's zero default retains automatic sizing for other installations.

## Workshop builder acceptance

The owner-provided `logs/podgo.sh` synchronizes this worktree into the workshop
builder. Run Go builds/tests/vet, linters, Helm and envtest there, never on the Mac.
The helper recreates its synchronized directory on every call; preserve live
scenario output outside that directory before another sync, and copy the JSON
artifacts back to the report workspace.

`builder-egress.yaml` grants only Pods labelled `app=cozyai-builder` in
`tenant-aiprov` TCP access to the Kubernetes API entity. `deploy.sh` applies this
bootstrap policy from its immutable Git snapshot. It adds no RBAC permissions.
An acceptance runner additionally needs kubectl and a private, uncommitted
`~/workshop.txt` containing only context `admin@workshop`. Remove that temporary
credential copy after acceptance. Do not place credentials in the synced tree.
