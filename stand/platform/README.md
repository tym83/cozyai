# Platform GitOps bootstrap

Fetch main and wait for its `images` workflow, then run:

```sh
stand/deploy.sh origin/main
```

The script pins Flux's GitRepository and platform image tags to the resolved
commit (`sha-<40 hex>`). For a chart-only correction, an explicitly set
`COZYAI_IMAGE_REVISION` may reuse a previously built immutable image revision;
the deployment output records both revisions. The default keeps them identical. Controller digest overrides are cleared so an upstream
chart default cannot silently override the selected revision. It applies the
HelmRelease, waits for the certificate and exact Deployment revisions, and runs
strict public HTTPS and root-ingress-to-Pod health checks. A response must identify
the expected component; generic 200 or an unrelated backend cannot pass.

The stand enables gateway (three replicas), meter, serverless and the merged
model controller. Sandbox API is enabled when its implementation merges. Serving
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
