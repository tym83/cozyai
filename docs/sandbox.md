# Sandbox pools and API

The controller uses [agent-sandbox v1.0.12](https://github.com/kubernetes-sigs/agent-sandbox/releases/tag/v1.0.12), with `agents.x-k8s.io/v1beta1` Sandbox and `extensions.agents.x-k8s.io/v1beta1` SandboxTemplate, SandboxWarmPool and SandboxClaim. This version's claim field is **warmPoolRef**, not sandboxTemplateRef. Workload bootstrap (task 12d) must install core **and extensions**, including these CRDs; upstream Helm chart version is 0.1.5. Installation remains bootstrap-owned; this reconciler reports missing APIs and retries.

## Deployment

Enable `components.sandboxApi.enabled` and set `sandboxApi.credentialsSecret` to a Secret in `cozy-ai` with:

- `DATABASE_URL`: the platform Postgres URL.
- `hmac-keys.json`: JSON map of gateway HMAC key ids to base64-encoded **same key bytes**. Include both current and previous ids during rotation, then roll API replicas. These are the gateway pepper bytes, not API keys.

Set the controller's `--domain` to the platform domain. Enable the sandbox ingress on `ai.<domain>` with its public TLS certificate. Both `/v1/sandboxes` and `/internal/sandbox/admission` must route to sandbox-api port 8080. No workload-to-management pod-network connectivity is assumed. The workload API server must trust the public certificate chain and reach that HTTPS host.

The controller installs a fail-closed ValidatingWebhookConfiguration in each workload cluster. It selects sandbox pod CREATE requests in the tenant namespace. A generated 256-bit per-tenant token in management Secret `cozyai-sandbox-webhook` authenticates the webhook URL (Kubernetes webhook clients do not support custom Authorization headers). The chart disables NGINX ingress access logging and response buffering, and sets a 310-second read timeout for exec streams. With another ingress implementation, configure equivalent settings. Do not log admission URL paths at the ingress or API. Keep that Secret stable; changing it requires reconciliation of the workload webhook. It grants only pod admission accounting for that tenant, never public API access. Secrets and runtime claims are not mounted in customer pods.

Domain egress additionally requires Cilium and a digest-pinned CoreDNS image via controller `--sandbox-dns-image` (the controller chart accepts it in `controller.extraArgs`). The node image must supply a `gvisor` RuntimeClass before pools with `runtime: gvisor` can start. Pool images must run as UID/GID 1000, keep their primary process alive and contain the commands users execute; files operations require `cat` and `sh`. `/workspace` is an ephemeral emptyDir.

## Isolation, quotas and lifecycle

All customer objects go through the workload resolver, including provider-tenant sandboxes. There is no management-cluster fallback. Remote templates, policies, warm pools, DNS ConfigMaps and webhook configurations use server-side apply with `cozyai-controller`. Policies and admission are installed before templates can produce pods.

Pods have no ServiceAccount token, no privilege escalation, no host namespace or host mounts, dropped capabilities, non-root user and RuntimeDefault seccomp. The optional DNS sidecar has only NET_BIND_SERVICE. Each sandbox's DNS listens on 127.0.0.1; pods without allowed domains have no usable DNS. Cilium's DNS proxy permits only listed names through kube-dns, and only HTTP/HTTPS to corresponding public addresses. The default agent-sandbox policy is disabled explicitly: its public-internet allowance would otherwise defeat default deny.

Both ingress and egress default to deny. Cilium explicit denies cover other pods, API server, node identities, private/loopback/link-local/metadata ranges, IPv6 equivalents and resolved public gateway addresses. Gateway names and wildcard parents cannot appear in allowedDomains. Failure to resolve the gateway or absence of Cilium for a nonempty allow-list prevents readiness. Existing unrelated permissive NetworkPolicies must not select sandbox pods on non-Cilium clusters, because Kubernetes allow policies are additive. DNS and network enforcement require cluster-level validation with the deployed CNI.

Warm capacity accounts for CPU, memory and pod-count ResourceQuotas, including the DNS sidecar. Unobserved quota usage prevents growth. Kubernetes quota admission is the final atomic enforcement point when pools race or a quota changes. Desired warm capacity ramps up by `replenishPerMinute`; additionally every actual pod creation (including automatic replenishment after claims and failed pods) passes a rolling-minute limiter stored in a management Lease. This bounds creation across API replicas and restarts. At quota or rate exhaustion, upstream retries; clients see a pending claim rather than an over-quota pod. Cold claims use the same quota and refill limiter. Scoped ResourceQuotas remain enforced by Kubernetes admission; proactive capacity calculation uses unscoped quotas.

Meter admission is required before API claims and warm provisioning. Warm and claimed pods carry `sandbox-warm` and `sandbox` product labels respectively, plus tenant, pool and billable labels. The controller refreshes claim classification every five seconds. It publishes Ready/Suspended conditions, observedGeneration, workload location, warm/active counts and transition Events.

Idle and absolute expiry are persisted on claims; the controller sweeps every five seconds and upstream enforces absolute `lifecycle.shutdownTime` with `shutdownPolicy: Delete`. Expiry deletes use resourceVersion preconditions to avoid racing activity updates. User or meter suspension removes claims, warm pools and pods with an Event; sessions are not restored on resume. The parent finalizer holds deletion until remote customer pods disappear, retaining network isolation while metering finalizers run. The namespace-wide webhook/token remain reusable by subsequent pools; the pool's refill Lease is garbage-collected with its owner.

## HTTP API

Use an API key as `Authorization: Bearer sk-cozy-...`. Creation derives the tenant from the shared Postgres key projection, checks revocation, expiry and source CIDRs, reads the current SandboxPool and calls meter admission. CIDRs use the connection peer address; untrusted forwarded headers are ignored. Behind ingress, restricted keys require a trusted source-preserving proxy arrangement. There is no local authentication or session cache.

`POST /v1/sandboxes` with `{"pool":"python"}` returns 202 with `id`, `tenant`, `url`, `expiresAt` and a random `token`, returned once. The runtime SandboxClaim stores only SHA-256 of the 256-bit token. A GitOps-managed **pool** can be used: creating runtime claims does not edit its spec.

Use the returned URL `/v1/sandboxes/{tenant}/{id}` and either that sandbox's token or a valid API key from its tenant:

| Method and suffix | Request | Result |
| --- | --- | --- |
| GET | — | 200 Ready or 503 sandbox_pending; retry pending claims |
| POST `/exec` | `{"command":["python","-c","print(1)"]}` | NDJSON stdout/stderr chunks followed by exit record; output flushed immediately |
| PUT `/files?path=/workspace/file.txt` | raw bytes, maximum 8 MiB | 204 |
| GET `/files?path=/workspace/file.txt` | — | streamed bytes; `X-Sandbox-Error` trailer on failure |
| DELETE | — | 204; subsequent use of the token fails |

Paths must be canonical under `/workspace`; paths are passed as argv, never interpolated into shell source. A sandbox user can already execute arbitrary code within its own container; this path restriction is not a filesystem jail. Exec uses the resolved workload API's pods/exec SPDY transport, never a sandbox IP or a management-cluster pod. The backing pod must be Running/Ready and owned by the Sandbox referenced by this claim; the Sandbox must in turn be owned by the claim UID. Exec is bounded by request cancellation, five minutes and absolute session expiry. Files are ephemeral and disappear on deletion.

Errors use `{"error":{"code":"...","message":"..."}}`. Wrong sandbox/tenant tokens are rejected. Suspended pools return 409, expired sessions 410, meter denial 402, unavailable admission/capacity 503. Configuration claims marked `ai.aenix.io/managed-by: gitops` refuse public write methods with 409 `managed_by_gitops`; change them in Git.

## Verification

Fake-client tests cover repeated reconciliation and SSA options, safe template rendering, domain validation and deny rules, local DNS, quota headroom, persisted warm ramp, no management fallback, idle/absolute cleanup, suspension and retention of policy during pod finalization. HTTP tests cover claim schema, token isolation, multi-replica state, meter refusal, streaming stdout/stderr, expiry, file paths, deletion and GitOps refusal. Concurrent webhook tests enforce a shared rolling limit. Postgres CI tests verify key lookup, key rotation candidates, CIDRs, revocation and expiry.

No local Docker/kind or workshop changes are needed. Tests do not measure the DESIGN C5 two-second warm-start target or prove packet-level CNI enforcement; those require the deployed workload cluster and are not claimed by unit tests.
