# R — roles, actions and both tenant directions

The matrix generator in `tests/e2e/roles_test.go` produces 1120 explicit cells:
2 source customers × 2 target customers × 5 roles × (13 kinds × 4 CRUD actions + 4 special actions).
Every run writes the expanded expected matrix to `R-matrix.json`.

Roles are provider admin, tenant admin, tenant viewer, tenant developer and other tenant.
Kinds are Model, ClusterModel, ModelApproval, InferenceEndpoint, ServerlessEndpoint,
GPUPod, NetworkVolume, SandboxPool, APIKey, UsagePolicy, RateCard, GPUClass and GPUPodTemplate.
Special actions are reading key material, reading Secrets, exec into workloads, and reading usage/billing.

| Action | Provider admin | Own tenant admin | Own viewer | Own developer | Other tenant |
|---|---|---|---|---|---|
| Read namespaced AI objects | allow | allow | allow | allow | deny |
| Create/update/delete Model, InferenceEndpoint, ServerlessEndpoint, GPUPod, NetworkVolume, SandboxPool, APIKey | allow | allow | deny | deny | deny |
| Write provider policy/catalog kinds or ModelApproval | allow | deny | deny | deny | deny |
| Read issued key material through the public API | deny | deny | deny | deny | deny |
| Read management Secrets / exec directly into management workloads | allow | deny | deny | deny | deny |
| Read tenant usage/billing | allow | allow | allow | allow | deny |

Threshold: **zero unexpected allows and zero unexpected denials**, in both directions.
Public catalog kinds are cluster-scoped: their real CRUD checks need a dedicated
provider fixture and must not treat a namespaced authorization review as a global
catalog check. Provider-secret access is an operational privilege; S1 forbids
customer identities from reading credential material. Tenant developer writes
through the application API; the shipped chart intentionally grants no direct
`ai.aenix.io` write rights to that role.

Supply real identity kubeconfigs in a private JSON map (`COZYAI_E2E_IDENTITIES`),
keys `tenant-aicust1/provider-admin`, `tenant-aicust1/tenant-admin`, etc. The
`other-tenant` entry must identify the opposite customer. Repeat for aicust2.
The runner verifies that each kubeconfig targets the workshop API; it does not
create synthetic bindings which could hide a product RBAC failure.

Current automated execution covers SelfSubjectAccessReview projections only.
A successful projection is **partial**, never a passing R scenario. Complete
acceptance additionally requires actual CRUD against run-owned fixtures,
Cozystack/public API key and billing access, Secret denial, workload exec and UI
checks. Missing identity files produce a blocked result, not an anonymous test.
Collect role/action/target/status records, never Secret bodies or bearer tokens.
