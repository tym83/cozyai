# Bank acceptance scenarios

## Identity task — K6: corporate identity and emergency operator access

Owner: identity. No GPU or RDMA hardware is required.

| Check | Executable evidence | Acceptance threshold |
|---|---|---|
| Signature, issuer, audience, expired token, unverified certificate header, foreign tenant, missing MFA | `go test ./internal/identity ./internal/gateway/... ./internal/serverless/...` | 0 unauthorized successes |
| Issuer namespace isolation | `TestIssuerNamespacing` | 0 shared principal IDs across distinct issuers |
| Group provisioning, membership readback, deactivation, deletion | `python3 tests/e2e/identity.py scim --url … --token-file …` | full lifecycle ≤30 s; 100% disposable objects deleted; unauthenticated discovery 401 |
| MFA and broker policy rendering | `go test ./tests/identity` | every human flow requires OTP; 0 password grants |
| PAM approval, recorder and audit failures | `go test ./internal/pam` | 0 credentials disclosed on failure; TTL ≤600 s (+5 s server-clock allowance) |
| Browser MFA and PKCE | `tests/identity/mfa_ci.py` in CI | 0 codes after password alone or invalid OTP; valid OTP issues ≤300 s token |
| Real SCIM reconciliation | `.github/workflows/identity.yml` | 2 consecutive successful realm imports; lifecycle passes |
| Upstream group removal / deactivation | Bank pilot: obtain token, revoke directory membership, retry with old token and refresh | old token rejected within 300 s; refreshed token grants 0 removed memberships |
| Corporate providers | Bank pilot: Entra, Okta, Ping, each OIDC and SAML | all 6 combinations pass login/MFA, group isolation and logout; 0 bypasses |
| Limits and billing parity | `tests/e2e/identity_auth.py` against test model and serverless endpoint | same tenant limits; 0 cross-tenant events; usage delta ≤1% for equal workload |
| Recorded recovery | Bank PAM pilot: approved and denied incidents | credential TTL ≤600 s; 100% accepted sessions recorded and correlated to ticket/subject; SIEM delivery ≤60 s |

CI publishes `k6-evidence.json`. Unit tests and rendered flows do not replace the
six real vendor integrations, interactive MFA or a deployed recorder test. The
pilot rows are acceptance gates, not results claimed by the software-only run.

## Identity task — K7: bank-owned external keys and crypto-shredding

| Check | Executable evidence | Acceptance threshold |
|---|---|---|
| KMIP/AWS/Azure/GCP/transit seal manifests | `TestExternalSeals` | all 5 render; 3 Raft replicas; TLS required; 0 inline credentials |
| Tenant transit rotation and deletion | `python3 tests/e2e/identity.py shredding --url … --token-file …` | prior ciphertext decrypts after rotation; deletion and 10 consecutive decrypt denials ≤10 s |
| No encryption access to other tenant KEKs | Bank OpenBao policy probe | 0 successful encrypt/decrypt/export/delete calls outside assigned tenant |
| External seal custody (software fixture) | `tests/identity/seal_ci.py` in CI | 10 sealed/unavailable observations during revocation; recovery ≤120 s |
| External bank KMS outage | Appliance/cloud probe: revoke test wrapping-key permission, seal/restart disposable OpenBao, restore permission | 0 successful unseals while revoked; recover ≤120 s after restoration |
| KMIP interoperability | Thales CipherTrust and Entrust appliance probes with production TLS/algorithms | 100 encrypt/decrypt cycles, 0 errors; restart/unseal ≤120 s |
| Irreversible deletion | Bank disposal exercise, including restored snapshots and replicas | 0 successful decrypts in 10 attempts per copy; evidence for every KEK version and backup |

CI publishes `k7-evidence.json` from real OpenBao transit. Appliance/cloud custody,
snapshot erasure, and an external KMS call for every DEK operation are separate
qualification gates: a transit dev instance or successful seal render proves none
of those. KMIP appliance probes require bank hardware/service credentials, not GPU
hardware. Shared seal destruction is prohibited in the tenant-offboarding test.

### K7 isolated tenant custody and restored-copy retirement

- Render `openbao.tenantInstances` for two tenants: two distinct Raft releases,
  explicit bank key IDs and TLS Secrets, no shared release/PVC identity; duplicate
  key IDs and environment key overrides must yield **0 accepted renders**.
- `TestBootstrapRejectsTenantBeforeRemoteCalls`: malformed/non-tenant names cause
  **0 OpenBao calls**, including mount and audit setup.
- `tests/identity/retirement_ci.py` in CI uses real Raft snapshots. Restore a tenant
  snapshot and prove successful decryption before retirement. Stop all live copies,
  delete its bank wrapping key, restart original and restored copies: **10 denials
  per copy**, **10 successful decrypts** for the unaffected tenant, total denial
  observation **≤30 s**. Recreate the same bank key name: **10 more unseal denials**.
- Bank appliance/cloud probe adds destruction receipts for **100% of wrapping-key
  versions and recoverable copies**. Scheduled deletion is not counted as final
  destruction until the bank KMS confirms completion. This credential-dependent
  check uses the same retirement order; it is not replaced by a render test.

### K6 — broker protocol integration (identity)

CI uses a separate upstream Keycloak realm as an OIDC/SAML protocol fixture.
For each of the two protocols, the browser must complete signed upstream login,
receive no authorization code before local OTP, reject one invalid OTP, and
complete PKCE with the mapped group and MFA assurance in <60 seconds. Access
token lifetime must be <=300 seconds. The linked local user starts with zero
platform groups, so the assertion tests the upstream mapper rather than a
preassigned membership. This fixture is not Entra/Okta/Ping certification; run
the bank's six vendor/protocol combinations with its actual metadata separately.
Driver: `tests/identity/broker_ci.py` (isolated CI only).

### K6 — deployed PAM handoff (identity)

Run `tests/e2e/identity_pam.py` on a dedicated test target: four unauthorized
requests must return the specified 4xx; one approved recorded handoff must yield
a token accepted by the real Kubernetes API within 60 seconds. JWT subject and
audience must equal the configured target, and lifetime must be <=605 seconds.
No credential may appear in evidence output. For the emitted session ID, require
exactly one durable recording and both correlated request/issuance receipts in
the bank SIEM. Recorder/SIEM inspection is an external integration check, not
inferred from the hook's HTTP 200.
