# Platform GitOps bootstrap

Run `stand/deploy.sh origin/main` after fetching main and verifying its `images`
workflow succeeded. The script resolves a Git revision and pins both Flux's
GitRepository and all image tags to that revision (`sha-<40 hex>`). It installs
the platform chart with a HelmRelease, waits for Ready, then probes the public
serverless and meter health routes. No Helm CLI install or runtime database seeding occurs.

The bootstrap currently enables serverless and meter: controller, gateway and sandbox API
binaries on main are placeholders. Enable each component after its chart and executable merge; add
its public health check and component-specific secret projection at the same
time. The meter ingest route `/internal/meter/v1/intervals` exposes only the exact
per-cluster-token-authenticated endpoint. The serverless `/v2/` ingress includes
all client and token-authenticated worker paths, never the controller API.

`secrets.sh` reads the existing Postgres and Valkey credentials from tenant-aiprov
and creates `cozyai-serverless` and `cozyai-meter` once. Values pass through stdin/process memory,
not command arguments or disk. Existing peppers are retained. A conflicting
create fails safely instead of rotating credentials. Never use shell tracing.
Postgres uses TLS (`sslmode=require`); CA verification is not yet configured.

The chart necessarily installs its CRDs and platform ClusterRoles; those are
owned by Flux, not by manual kubectl changes to other tenants. All direct
namespaced operations remain in the four allowed stand namespaces. The only
direct cluster-scoped bootstrap is creation of the platform namespace.

The separate health Ingress rewrites `/healthz/serverless` to `/healthz` on port
8081. It shares the public host's TLS secret. Only that path is exposed, not
metrics. The corresponding NetworkPolicy admits ingress-controller connections
to 8081. Review ingress namespace selectors when tightening health networking.
