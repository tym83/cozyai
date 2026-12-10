# Platform hardening

OTLP trace, metric and log exporters use the approved TLS policy explicitly:
their transports do not inherit the process default. Signal-specific OTEL CA
and client certificate/key settings override generic settings; corporate roots
are merged, invalid trust and incomplete client identities fail initialization.
Exporter proxy, endpoint, authentication and timeout settings retain their OTEL
semantics. Strict FIPS evidence includes telemetry and model-risk paths.
Gateway object storage and audit-retention verification explicitly use the same
corporate TLS/proxy policy instead of the S3 SDK's independent default transport.
The strict profile exercises an authenticated S3 Object Lock request.

The bank profile covers platform Go services and Kubernetes objects. It is not a
certification of the whole platform, the cluster OS, Python inference engines,
GPU firmware or customer images. Treat those as separate assurance boundaries.

## Cryptography

Use Go 1.26.11 or later in the 1.26 series; CI must not select the initial
1.26.0 TLS defaults for strict-mode runs. Dependencies are fetched before
applying the test-only strict runtime setting.

Every platform Go binary calls `security.Startup` before creating clients or
listeners. It checks an RFC 4231 HMAC-SHA256 vector. Go's cryptographic module
performs its own integrity and algorithm self-tests. FIPS images are built with
`GOFIPS140=v1.0.0`; a linked module requirement prevents `GODEBUG=fips140=off`
from silently disabling FIPS mode. Standard images are not FIPS images.

Use the version tag with suffix `-fips`, preferably pinned by digest. The
model-artifact helper in the downloader has the same build policy; Python,
OpenSSL and model-signing dependencies in that image are outside the Go module
boundary. A downloader suffix alone does not certify its Python cryptography.

The frozen Go module has [CMVP certificate 5247](https://csrc.nist.gov/CSRC/media/projects/cryptographic-module-validation-program/documents/security-policies/140sp5247.pdf).
Deployment must satisfy its operating-environment and security-policy conditions.
The [Go FIPS guide](https://go.dev/doc/security/fips140) explains this boundary.
Never substitute `latest` for the frozen module in an approved release.

Outbound default HTTP transports and the meter admission webhook require TLS
1.2 or later. TLS 1.2 permits only ECDHE RSA/ECDSA with AES-128/256-GCM; P-256
and P-384 are the configured groups. The FIPS module restricts TLS 1.3 and
other standard-library TLS users. The ingress controller terminates external
TLS: configure that controller with TLS 1.2/1.3 and the same approved suites.
An application chart cannot alter a shared ingress controller's TLS policy.
Internal plaintext services need the deployment's approved mTLS/service-mesh
profile where encryption in transit is required.

CI executes authentication, signatures, S3, TLS, usage and gateway paths with
`GODEBUG=fips140=only`. This is a test-only fail-fast setting, not a production
recommendation. Static import review rejects unreviewed primitives. Valkey
script cache hashes are obtained from the server, not computed using SHA-1 in
Go. Deterministic fallback batch request IDs use SHA-256 UUIDv8; existing stored
batch results remain keyed by batch and line. Strict limits tests require an
external Valkey service because the in-process fake implements SHA-1 itself.

## SSH and browser terminals

In FIPS mode (the FIPS image, or any process with an active FIPS 140-3 module)
the shared pod-access gateway permits NIST P-256/P-384 ECDH, AES-128/256-CTR
with HMAC-SHA256 (including encrypt-then-MAC), ECDSA P-256/P-384 and RSA-SHA2
signatures. RSA keys must be at least 2048 bits. Unsupported host keys fail
startup; GPUPod reconciliation rejects unsupported authorized keys. SSH GCM
with caller-selected IVs is deliberately excluded from the strict Go profile.
The standard build keeps the `golang.org/x/crypto/ssh` defaults and also accepts
Ed25519 host and user keys; RSA keys below 2048 bits are rejected in both modes.
The TLS TCP gateway uses the same TLS policy as other services.

FIPS images explicitly reject browser WebSocket terminals (HTTP 503): RFC 6455
requires a SHA-1 handshake, which the strict approved-algorithm profile refuses.
Use SSH or the TLS TCP gateway in that profile. Standard images retain browser
terminals. Tests cover both the standard browser flow and the FIPS refusal;
this is an explicit protocol boundary, not a skipped test.

`cozyai` CLI and `pod-access` have standard/FIPS distroless image variants too.
Bootstrap projects corporate trust before installing the remote meter-agent and
passes the operator's corporate/private settings into its chart. Flux post-render patches inject corporate trust/proxy into the pinned Kueue,
agent-sandbox and Spegel controllers (including Spegel's configuration init
container). The same mechanism hardens older meter-agent chart revisions that
ignore the new values. Patches preserve original args, credentials and mounts,
and label these Pods for the private egress policy. Custom chart replacements
must preserve these workload/container contracts and be render-audited. Third-party
binaries remain outside the platform Go FIPS image inventory. Spegel's Helm
post-delete hooks only clean node configuration; Flux does not post-render hooks.
Node runtime/registry trust and proxy configuration must be managed by the bank,
including Spegel's privileged containerd socket boundary.

## Corporate network

Both charts accept the same `hardening` values:

```yaml
hardening:
  caBundleConfigMap: corporate-roots
  httpProxy: http://proxy.bank.internal:3128
  httpsProxy: http://proxy.bank.internal:3128
  noProxy: localhost,127.0.0.1,.svc,.cluster.local
  privateOnly: true
  internalIngressClass: bank-internal
  privateEgressCIDRs: [10.20.0.0/16, 192.168.40.10/32]
```

Create the ConfigMap in the release namespace with key `ca-bundle.crt`. Supply
the complete approved PEM trust bundle, including roots required for public
services if those remain allowed. This replaces the effective Go trust file;
it is not a request to trust every system root. Never put proxy passwords in
values. Use a bank-managed authenticated egress gateway if credentials are needed.

Every chart component receives upper/lowercase proxy variables and Go, Python,
curl and Node trust variables. The controller projects a validated CA ConfigMap
into each workload namespace and injects it into all containers and init
containers through `core.Apply`, including nested CRD pod templates. The
reserved env variables override user entries. New reconcilers must use this
common apply path. A client that ignores proxy/CA environment variables needs
its own adapter; arbitrary user applications cannot be made compliant merely
by mounting a bundle. JVM trust stores require an application-specific adapter.
Restart long-lived processes after CA changes because TLS pools may be cached.

In private-only mode, platform and generated ingresses use the explicit internal
class. Public LoadBalancer/NodePort/externalIP Services are rejected by the
controller. Namespace egress allows DNS and only listed RFC1918/ULA CIDRs;
public grants in controller-managed NetworkPolicies are rejected. Configure
proxy addresses, Kubernetes API, storage and private workload routes explicitly.
NetworkPolicies are additive: do not install another policy granting public
egress. The live audit checks the union of namespace objects. The internal
IngressClass must actually point to a privately addressed controller, and private
DNS/TLS secrets must be provisioned by the bank. Changing a class name alone
cannot convert a public load balancer to a private one.

Private webhook callback hosts require the operator-owned
`serverless.webhookAllowedHosts` exact allow-list; loopback/link-local/metadata
addresses remain forbidden. Corporate-proxy webhook requests keep destination
checks and never silently fall back to direct egress.

Set `gateway.ingress.host` for an arbitrary API hostname; `domain` remains the
fallback. Serverless, meter and controller workload domain/class/issuer settings
are independently configurable. Workload clusters still use authenticated HTTPS
routes; private DNS and routing replace public reachability, never authentication.

## Container and namespace profile

Platform images use distroless and UID/GID 65532. Charts set non-root,
read-only root filesystem, RuntimeDefault seccomp, no privilege escalation and
drop ALL capabilities. Writable journals and temporary files use explicit
volumes. The downloader uses distroless Python with dependencies installed in a
separate build stage. Third-party engine images retain their own supply chain.

Audit rendered or live objects:

```sh
helm template bank charts/cozyai-platform -n cozy-ai | go run ./tests/e2e/hardening
kubectl -n cozy-ai get pods,deployments,statefulsets,daemonsets,jobs,cronjobs,services,ingresses,networkpolicies -o json |
  go run ./tests/e2e/hardening --private-only --internal-ingress-class=bank-internal --corporate-ca --proxy
```

The CIS-style profile checks Pod specs, init/ephemeral containers, host
namespaces, hostPath, capability grants, seccomp and rootfs. It fails on zero
Pod coverage. It is deliberately a namespace-object assessment, not kube-bench
node/control-plane certification. Use the bank's kube-bench distribution for
node, kubelet, etcd and API-server controls.

## Identity components

The [Keycloak config CLI](https://github.com/adorsys/keycloak-config-cli) CronJob is non-root with read-only rootfs and a bounded
`/tmp`. Its Temurin entrypoint imports every PEM certificate from the corporate
bundle into a temporary JVM truststore (`USE_SYSTEM_CA_CERTS`); it also receives
`KEYCLOAK_HTTPPROXY`. Generic workload JVMs still need their own adapter.
Identity mTLS listeners use the common TLS policy, with separate client CA roots.

OpenBao HelmRelease values set explicit pod/container security contexts, a writable
bounded `/tmp`, corporate roots/proxies and approved TLS 1.2 suites. Its image is
third-party, outside the Go FIPS build boundary. `openbao.imageRepository` and
`global.imageRegistry` select a bank-approved mirror/build. In private-only mode,
set `openbao.chartRepositoryURL` to the bank's chart mirror; the public default
is rejected. The K9 driver renders the nested OpenBao chart and audits its actual
Pod templates. For disconnected testing set `OPENBAO_CHART` to a local 0.30.8 chart
or `OPENBAO_CHART_REPOSITORY` to the approved mirror.

The application TLS policy also rejects negotiated non-AES-GCM TLS 1.3 suites in standard builds, before application data (including resumed sessions). Existing identity verification callbacks are preserved. FIPS builds additionally constrain algorithm execution inside the validated Go module.

The downloader runtime uses distroless Debian 13 and a CPython 3.12 overlay
from the matching Debian 13 builder: ModelScan currently requires Python <3.13.
The base system Python is retained but the entrypoint explicitly selects 3.12.
Both architectures exercise native-extension imports and the real signing CLI.
ORAS 1.4.0 and the Python signing stack are included in the image SBOM/scan;
they remain upstream components, outside the platform startup-check inventory.

## Enterprise and evaluation integration

The inventory now covers eleven platform Go commands (22 standard/FIPS image
variants) plus five Python images: evaluation, red-team, training-smoke, training
and guardrails-worker. The Python images
receive the same distroless/non-root/rootfs, corporate trust/proxy and release
SBOM/VEX/provenance controls, but have no `-fips` alias: their Python/ML engines
are not made FIPS validated by a Go build flag. The enterprise CLI checks the
Go policy before creating Kubernetes or database clients.

Evaluation, garak and PyRIT Jobs use `core.Apply`, including corporate ConfigMap
projection and private egress policy; unit/render and real API-server envtest
checks cover this path. Agent quotas use Redis-generated script SHA values and
run their distributed concurrency check against real Valkey under strict FIPS.
The Python engine stack is pinned to patched compatible releases and exercised
on amd64/arm64 without model downloads or GPUs. Selected native libraries carry
their actual Debian package metadata into the distroless image for scanning.
Evaluation and red-team replace the builder's setuptools with 80.10.2. Runtime
checks inspect both installed and vendored distributions and reject setuptools
below 80.10.2, jaraco.context below 6.1.0, or wheel below 0.46.2, including both
red-team virtual environments. This covers CVE-2025-47273, CVE-2026-23949 and
CVE-2026-24049; remaining scan findings retain their actual VEX status.
Python runtimes overlay Debian's patched `libssl3t64` (>=3.5.10-1~deb13u1)
onto the pinned Debian 13 distroless base, preserving its real dpkg metadata.
The build rejects older packages and multiarch runtime probes require the loaded
OpenSSL library to be >=3.5.10. No package manager or shell enters the final image.
Go JOSE uses v4.1.6, including the upstream 4096-bit JWK RSA modulus limit;
larger RSA keys are rejected instead of raising that denial-of-service bound.

Training integration adds two standard Python image subjects (27 total release
subjects). Both use distroless Debian 13 with CPython 3.12. CUDA training is
amd64-only and is not Go FIPS. Its source archive is SHA-256 pinned to upstream
LLaMA-Factory commit `c43870d3a1d9f84ee57b0855ea4b74aaf9ccf8db`. The training-only
build removes the unused Gradio WebUI dependency and explicitly patches the
upstream datasets/accelerate version bounds to the versions in
`images/training/runtime-constraints.txt`; patch-context drift fails the build.
These are maintained compatibility patches, not an unmodified upstream image.
The runtime now uses PyTorch 2.15/CUDA 13.2 instead of the former CUDA 12.4 base.
Bank operators must qualify the matching NVIDIA driver and NCCL/RDMA fabric
before GPU adoption; no physical GPU compatibility is inferred from CPU CI.
Native RDMA libraries/provider configuration and their package metadata are
included. DeepSpeed/FlashAttention extensions are not bundled; configurations
requiring them need a separately qualified runtime.

`tests/e2e/training-runtime.py` runs the actual LoRA training engine for two CPU
optimizer steps on a locally generated tiny model, verifies optimizer/scheduler
checkpoint files and resumes to step three. It downloads no model and runs with
non-root UID, read-only rootfs and temporary storage. CUDA/NCCL backend presence
is checked separately from hardware qualification. The release scan/provenance
and runtime tests must pass before this distribution is accepted.

TrainingRuntime pod templates pass through core.Apply, including corporate
roots/proxy and private egress validation. TrainJob creation intentionally
preserves Kueue ownership of suspend; the TrainJob contains no PodSpec. Training
containers have a read-only root filesystem, bounded 1 GiB /tmp and the existing
workspace/shared-memory volumes. Unit tests reject public object-store CIDRs.

Kubernetes API clients (including the CLI and remote workload resolver) explicitly
apply the bank TLS policy to client-go's independent transports. Corporate roots
are combined with the configured cluster roots; invalid roots and disabled
certificate verification fail closed. HTTP/2, bearer/auth wrappers, client
certificate callbacks and SPDY exec are preserved. The policy clones cached
HTTP transports and retains their lifetime owner for certificate rotation.
Tests cover the real client-go transport, unapproved TLS rejection and new
configuration factories without the policy.

Garak reports use `total_evaluated` in current releases; legacy `total` remains
readable. Conflicting counters or unscored outputs cannot produce a passed
evaluation. See the [upstream report schema](https://reference.garak.ai/en/latest/reporting.html).

Kubernetes clients reload cluster CA files and corporate bundles on requests at
1-second intervals. Tests require revoked and restored roots to take effect
within 3 seconds. Invalid bundles fail closed. Idle pools and TLS sessions are
invalidated; active streams revalidate on reconnection. An explicit corporate
bundle replaces system roots and is merged with explicitly configured cluster
roots. HTTPS proxy and API server certificates retain separate identities.

Guardrails integration adds a FIPS Go service and a standard distroless Python
worker (27 release subjects in total). Both containers receive corporate trust
and proxies. Explicit guardrails egress rules are rejected in private-only mode;
use hardening.privateEgressCIDRs. Gateway mTLS retains the client certificate
callback, merges peer and corporate roots, and applies approved TLS suites.
The real worker/CPU model test runs in CI; no model is downloaded on the Mac.
