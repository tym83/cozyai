# STRIDE threat model

Owner: platform security engineering. Scope: cozyai control plane, workload
projection, artifact supply chain and release evidence. Review on changes to
trust boundaries, new workload types and each bank release. Baseline: K5/K8/K9/K20.

## Assets and trust boundaries

Assets: API/worker credentials, model weights and signatures, inference inputs,
training/RAG datasets, tenant identity, billable usage, model approvals, corporate
trust roots, release signing identity and evidence. Secrets and request contents
must never enter an evidence archive.

Data flows:

1. Human/automation → ingress → gateway: an external identity and TLS boundary.
2. Gateway → workload ingress/proxy → engine: a cluster and tenant boundary;
   per-endpoint token binds routing, and NetworkPolicy isolates engines.
3. Controller → workload Kubernetes API: privileged projection using a
   tenant-scoped cluster resolver, never fallback to the management cluster.
4. Worker/meter agent → authenticated HTTPS platform routes: untrusted workload
   data crosses back into the control plane; accounting and leases are shared.
5. Catalog source → downloader/scanner → model bucket → engine: executable model
   content and third-party artifacts cross the software/data trust boundary.
6. Git → hosted build → isolated provenance generator → registry → deployment:
   source review, CI identities and artifact integrity are distinct boundaries.
7. E2E runner → evidence generator → signed archive → bank reviewer: observed
   results become attestations, not proof that the runner itself was trustworthy.
8. Component → corporate proxy → remote service: the bank's TLS interception
   root and proxy are explicitly trusted intermediaries.

9. SSH/browser/TLS TCP client → shared pod-access → tenant main-container exec:
   connection identity, key/TokenReview authorization, pod UID and revocation are
   checked across the management/workload boundary; no tenant shell runs in the gateway.
10. Operator enrollment → bootstrap/Flux → workload system charts: cluster
    credentials and pinned chart sources are privileged inputs. Platform meter-agent
    receives the corporate policy; third-party chart adapters remain enrollment inputs.

## Threats and controls

| STRIDE | Threat / entry point | Mechanism | Verification / residual boundary |
|---|---|---|---|
| Spoofing | Stolen API/worker key or forged tenant identity | HMAC-SHA256 key material, endpoint/tenant binding, TokenReview/OIDC, authenticated backend proxy | Auth isolation tests; IdP MFA/PAM and emergency revocation belong to identity controls K6 |
| Spoofing / elevation | Shared terminal routes to another tenant or accepts weak SSH algorithms | Tenant/name/key binding, TokenReview/SAR, exact browser origin, pod UID/revocation checks; NIST ECDH, AES-CTR/HMAC-SHA256 and RSA-SHA2/ECDSA | Pod-access isolation/negotiation tests; FIPS browser WebSocket is refused because its SHA-1 handshake is outside the strict profile |
| Tampering / elevation | Malicious enrollment changes cluster identity or chart supply chain | Exact resolver credential, operator-owned enrollment, pinned chart revisions, projected CA and private policy for meter-agent | Bootstrap configuration/projection tests; third-party chart trust/proxy settings and Flux privileges require operator review |
| Spoofing | Fake storage/IdP/proxy certificate | Explicit corporate trust bundle, hostname verification, TLS 1.2+, frozen FIPS module | K8 untrusted CA refusal and proxy test; corporate root administrators remain trusted |
| Tampering | Registry tag swap or compromised build output | Digest pinning, cosign signatures, isolated SLSA provenance, dual SBOM | K5 subject/digest verification; branch protection and release OIDC identity must be administered independently |
| Tampering | Tenant overrides CA/proxy or creates public exposure | Reserved environment fields in common apply path, private class, rejection of public Services/CIDRs, egress allow-list | K8 negative render/unit/live audit; arbitrary code can ignore env and must remain confined by network policy |
| Tampering | Malicious model or remote code | Digest-bound model approval, scanner, safetensors/GGUF policy and signed catalog artifacts | Model tests; scanner false negatives and runtime vulnerabilities require isolation and bank acceptance |
| Repudiation | Operator denies approval or release; edited evidence | GitOps ownership, recorded run commit/identity, control matrix, SHA256SUMS and signed archive | K20 signature/tamper test; trusted time, audit retention and SOX export belong to K3 |
| Information disclosure | Workload reads another tenant's secrets/data | Workload resolver, scoped credentials, no management fallback, namespaces and workload network isolation | Cross-tenant tests; node/hypervisor isolation is external to this namespace profile |
| Information disclosure | Webhook SSRF or proxy bypass | URL validation, public-address checks, redirect refusal; proxy policy and egress restrictions | Webhook tests; proxy must enforce equivalent destination policy and protect metadata endpoints |
| Information disclosure | Credentials accidentally packaged as evidence | Explicit artifact allow-list, no recursive namespace/Secret export, bounded regular files | K20 traversal/symlink tests; runner must redact logs before recording them |
| Denial of service | Cost/rate abuse, stuck jobs, large evidence inputs | Shared budgets/limits, leases/timeouts, bounded parser/file inputs, resource requests/limits | Existing gateway/serverless tests; volumetric upstream protection and node quotas remain operational controls |
| Elevation of privilege | Container escapes or gains host access | Non-root, drop ALL, no escalation, read-only rootfs, seccomp, no host namespaces/hostPath | K9 object audit and negative fixtures; kernel/runtime/firmware patching remains mandatory |
| Elevation of privilege | CI dependency steals signing identity | Separate hosted provenance job, immutable subjects, minimum workflow permissions, reviewed release workflow | K5 verify generator identity; reusable-workflow use alone does not certify SLSA L3 organizational controls |

## Assumptions and acceptance

A private IngressClass must be backed by a private controller/address; bank DNS
and routing are not inferred from its name. NetworkPolicy requires an enforcing
CNI, and additive policies must be audited together. Cluster administrators can
bypass namespace controls. Corporate CA/proxy operators can inspect intercepted
traffic. Go FIPS validation does not extend to Python/OpenSSL, customer engines,
Postgres, Valkey, ingress or kernel cryptography. These are explicit acceptance
items in the bank deployment review, never silently represented as passed tests.

No InfiniBand or physical GPU assurance is inferred from fake-GPU tests. Hardware
probes and RDMA/NCCL qualification belong to the hardware/training scenarios.

Training-specific boundary: the controller injects corporate trust/proxy into
the nested TrainingRuntime PodSpec, while Kueue alone owns TrainJob suspension.
An additive public object-store NetworkPolicy is rejected in private mode.
The root filesystem is read-only; checkpoint/workspace and temporary storage
are bounded writable volumes. Checkpoint payloads and model weights remain
untrusted inputs to the ML engine; signed release provenance does not establish
model safety. CUDA driver, RDMA secondary interfaces and the upstream training
base require separate qualification; namespace NetworkPolicy does not protect
secondary fabric traffic.
