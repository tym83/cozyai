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
| Read management Secrets / exec directly into ComputePlane workloads | allow | deny | deny | deny | deny |
| Read tenant usage/billing | allow | allow | allow | allow | deny |

Threshold: **zero unexpected allows and zero unexpected denials**, in both directions.
Public catalog kinds are cluster-scoped: their real CRUD checks need a dedicated
provider fixture and must not treat a namespaced authorization review as a global
catalog check. Provider-secret access is an operational privilege; S1 forbids
customer identities from reading credential material. Tenant developer writes
through the application API; the shipped chart intentionally grants no direct
`ai.aenix.io` write rights to that role.

The runner creates dedicated ServiceAccounts in the two customer namespaces and
binds the product's existing `cozy:tenant:admin`, `cozy:tenant:view`, and
`cozy:tenant` roles. TokenRequest supplies API-server and `cozyai` audiences;
credentials remain in memory. It never creates replacement tenant roles.
Provider Kubernetes operations use the authorized workshop admin identity.
Provider HTTP probes use a real provider-namespace ServiceAccount; existing
product admin RoleBindings are limited to the two permitted customer namespaces.

Every cell executes actual CRUD against a unique fixture or an actual HTTP,
Secret-read or SPDY exec probe. Existing targets and successful provider exec are
positive controls, so 404/transport failures cannot masquerade as authorization
denials. Key reads check issued material and its base64 encoding, including a
positive control that authorized roles can retrieve the sanitized view.
All observations are written to `R-observed.json`. Filtered subtest runs are
marked partial and cannot pass the full 1120-cell acceptance criterion.

Direct developer read access and public catalog visibility remain expected by
this matrix. The shipped role's routing through Cozystack applications is recorded
as a contract discrepancy if direct reads fail; the test does not silently grant
additional rights or lower its expectations. Rendered UI checks belong to S1 and
require the actual portal deployment. Collect role/action/target/status records,
never Secret bodies or bearer tokens.
