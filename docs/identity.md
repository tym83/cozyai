# Enterprise identity and bank-owned keys

The opt-in `identity` Helm values configure shared authentication for gateway and
serverless. Keycloak 26.8.1 supplies supported SCIM 2.0 (Apache-2.0); the pinned
keycloak-config-cli 6.6.0 reconciles the realm. This avoids a proprietary SCIM
extension. Keycloak itself, its highly available database, HTTPS hostname and
backup are prerequisites operated by the bank. The configuration CronJob uses a
confidential administrative service account; do not put its secret in values.

## Corporate tokens and workload certificates

Example values (replace all example addresses and group IDs):

```yaml
identity:
  enabled: true
  issuers:
    - issuerURL: https://login.microsoftonline.com/BANK-TENANT/v2.0
      clientID: api://cozyai
      groupsClaim: groups
      requiredAMR: [mfa]
      groupMappings:
        ENTRA-GROUP-OBJECT-ID:
          - {Tenant: tenant-bank, Role: developer}
    - issuerURL: https://identity.bank.example/realms/cozyai
      clientID: cozyai
      requiredACR: [urn:cozyai:mfa]
      groupMappings:
        /bank-developers:
          - {Tenant: tenant-bank, Role: developer}
  spiffe:
    spiffe://bank.example/ns/tenant-bank/sa/inference:
      - {Tenant: tenant-bank, Role: developer}
  tlsSecret: bank-api-tls
```

Use a separate L4 TLS passthrough hostname to each Service on port 8443.
The existing HTTPS ingress on port 8080 remains in place for bearer-token clients,
serverless workers and the exact public meter-ingest path. The TLS
Secret contains `tls.crt`, `tls.key`, and the workload CA bundle `ca.crt`. Without
`tlsSecret`, HTTPS may terminate at the trusted ingress, but SPIFFE authentication
is unavailable. Forwarded certificate headers are ignored. Client certificates
are optional for token calls and verified against the configured CA when supplied.
Exactly one URI SAN and an exact SPIFFE binding are required; a trust domain alone
never grants a tenant. Restart pods after TLS trust or credential rotation.

Each issuer must have an exact audience, explicit group mappings and an assurance
policy. `requiredAMR` requires every listed authentication method; `requiredACR`
accepts one listed level. When both are set, both must pass. Confirm claim semantics
with the bank IdP team. Entra v2 applications must request the optional `amr`
access-token claim in the resource app registration; an arbitrary `acr=1` is not proof of MFA. Entra group-overage
references do not grant membership; configure application-assigned groups or broker
through Keycloak. Okta custom authorization servers and Ping use the same issuer,
audience and group configuration. No unverified token claim determines privileges. The chart emits full Keycloak
group paths: use `/bank-developers` (including the leading slash) in exact
`groupMappings`; the realm group definition itself uses `name: bank-developers`.

Tokens older than 300 seconds require refresh, even when a corporate IdP issues
longer-lived tokens. `maxTokenAgeSeconds` may tighten that bound; maximum token
lifetime defaults to 7200 seconds and cannot exceed 86400. Clock skew for future
issuance is capped at 30 seconds. Expiry, not-before, signature, issuer and audience
are checked. A removed group can remain usable until this bounded token age expires;
configure upstream refresh/session revocation on SCIM deactivation.

`X-Tenant` selects an existing membership; it never grants one. Roles `admin`,
`developer`, `billing`, `viewer` are supported (legacy Cozystack `super-admin`,
`use`, `view` remain accepted). Billing and viewer identities cannot infer or submit
jobs. Identity IDs include issuer, subject and tenant to prevent cross-issuer quota
collisions. They enter the same request, tenant-policy and accounting path as API
keys. Serverless retains its existing endpoint queue/admission and GPU metering;
it does not introduce an independent per-user token budget. Worker registration
and worker authentication remain separate from client identity.

Legacy `gateway.config.oidcIssuer` cannot be combined with the corporate profile.
Key administration still requires Kubernetes SubjectAccessReview. Role mapping
alone cannot override Kubernetes authorization.

## Keycloak broker, SCIM and MFA

Set `identity.keycloak.enabled=true`, `url`, `realm`, `redirectURIs` (exact HTTPS
callback URLs), and a Secret named by `credentialsSecret`. Secret keys:
`KEYCLOAK_CLIENTID`, `KEYCLOAK_CLIENTSECRET`, `SCIM_CLIENT_SECRET`, plus names used
by provider substitutions. The administrative client authenticates in `master`;
grant only the target realm's required administration rights after initial bootstrap.

An OIDC provider entry for Entra, Okta or Ping:

```yaml
identity:
  keycloak:
    enabled: true
    url: https://identity.bank.example
    providers:
      - alias: entra
        protocol: oidc
        config:
          clientId: cozyai-broker
          clientSecret: $(env:ENTRA_CLIENT_SECRET)
          authorizationUrl: https://login.microsoftonline.com/BANK/oauth2/v2.0/authorize
          tokenUrl: https://login.microsoftonline.com/BANK/oauth2/v2.0/token
          jwksUrl: https://login.microsoftonline.com/BANK/discovery/v2.0/keys
          issuer: https://login.microsoftonline.com/BANK/v2.0
          defaultScope: openid profile email
    groups:
      - name: bank-developers
        realmRoles: [developer]
```

For SAML use `protocol: saml` and the bank metadata's `singleSignOnServiceUrl`,
`singleLogoutServiceUrl`, `idpEntityId` and `signingCertificate`. The chart forces
signature validation, signed assertions and signed authentication requests. Register
the Keycloak realm signing certificate at the IdP. OIDC forces JWKS signature
validation. `identityProviderMappers` accepts Keycloak mapper representations:
use exact upstream claims/group IDs to map to the declared groups, with `syncMode:
FORCE`; do not infer administrator membership from a display-name pattern. SCIM
may manage the same memberships; choose one authority per group to avoid competing
writers. The provider implementations cover all three vendors through standards;
vendor-specific conditional-access policies must be exercised in the bank pilot.

Browser authentication and post-broker login require OTP; password grants,
self-registration and remember-me are disabled. OTP enrollment is a required action.
The browser client uses PKCE S256 and emits `urn:cozyai:mfa` only through these
controlled flows. Do not add alternate grants, flow overrides, impersonation or token
exchange to this client without revalidating the assurance mapper. Service clients
have no MFA assertion. The bank must separately enforce MFA on Keycloak's master
administration realm and PAM administration.

SCIM endpoint: `https://<keycloak>/realms/<realm>/scim/v2`. Use the confidential
`cozyai-scim` client with client-credentials OAuth; its audience is this exact URL.
The client has `manage-users`, not realm administration; do not grant additional
admin roles. Keycloak protects administrative resources. The configuration CronJob
preserves provisioned users/groups across reconciliation. It runs every five minutes,
so credential rotation and configuration drift are reconciled without a Helm upgrade. Bootstrap configuration
and membership policy are Kubernetes objects; provisioned directory identities
remain in Keycloak's directory, never in the platform runtime database.

SCIM probe:

```sh
python3 tests/e2e/identity.py scim --url https://identity.bank.example/realms/cozyai/scim/v2 --token-file /secure/scim-token
```

## External seals, HYOK and crypto-shredding

`openbao.enabled` creates a Flux HelmRepository and HelmRelease: three Raft replicas,
TLS, persistent data/audit volumes, OpenBao 2.6.6 and chart 0.30.8. Supply the TLS
Secret and bank-owned KMS credentials via `openbao.secretEnvironment` references.
For KMIP use `BAO_KMIP_ENDPOINT` and `BAO_KMIP_WRAPPER_KEY_ID` in Secret env refs.
`sealCredentialsSecret` contains `client.crt`, `client.key`, `ca.crt`, mounted
at `/openbao/kms`; the seal receives file paths. Configure server name and
algorithm if the appliance requires them. Thales CipherTrust and Entrust must provide
KMIP Encrypt/Decrypt and a pre-created wrapping key. Their interoperability remains
a bank-appliance qualification check; an arbitrary KMIP server is not certified.

Supported seal choices: `kmip`, `awskms`, `azurekeyvault`, `gcpckms`, `transit`.
AWS uses `VAULT_AWSKMS_SEAL_KEY_ID` and region plus workload identity or Secret
credentials. Azure uses vault/key names and Azure workload credentials. GCP uses
project, location, key ring and crypto key plus workload credentials. Follow the
pinned 2.6 provider reference for the exact environment names. No credential goes
in a ConfigMap. Cloud KMS seals move to external plugins in 2.7; the chart rejects
that upgrade until plugin installation is implemented and qualified.

Initialization and recovery shares belong to the bank quorum; the chart neither
initializes OpenBao nor retains a root token. Initialize the first node once, let
Raft peers join, revoke the bootstrap root token and test recovery. TLS certificates
must cover the Service and Raft DNS names. KMS encryption/decryption rights must be
restricted to the wrapping key; platform operators must not administer that key.

Run `scripts/identity/openbao-bootstrap.sh` with `BAO_ADDR`, a short-lived `BAO_TOKEN`
and `TENANT=tenant-bank`. It enables a persistent audit device and transit engine,
creates a nonexportable tenant KEK, and a tenant-specific encryption policy. Bind
that policy to workload authentication through the bank's approved OpenBao auth
method. Ship `/openbao/audit/cozyai.json` durably to SIEM and alert on collector lag.

The external seal wraps OpenBao's root; transit wraps per-object DEKs under tenant
KEKs. A sealed process needs the bank KMS to recover them. Revoking the external
key does **not** erase keys already held by an unsealed OpenBao process. If the bank
requires an online external KMS decision on every DEK operation, use its separate
transit service as the encryption endpoint; seal-only integration is insufficient.

Crypto-shredding requires an approved deletion workflow: stop writers/readers,
remove key caches, enable `deletion_allowed` on the tenant transit key, delete it,
and verify old ciphertext fails. Destroy all key versions, not only the newest.
Old Raft snapshots can resurrect deleted transit keys: purge those snapshots and
replicas, or retire a dedicated external wrapping key for that tenant's isolated
OpenBao instance. Never destroy a shared seal key to offboard one tenant. Record
backup/key-destruction evidence before claiming irreversible deletion.

```sh
python3 tests/e2e/identity.py shredding --url https://bao.bank.example:8200 --token-file /secure/test-token
```

The probe uses only a random disposable test key, checks rotation preserves prior
ciphertext, deletes the key, and requires ten consecutive decrypt failures. It does
not prove appliance interoperability, snapshot erasure or live-process memory erasure.

## PAM break-glass and SIEM contract

`gateway.config.pam` enables `POST /admin/v1/breakglass` on the direct TLS listener.
Configure `proxyIDs` (exact PAM SPIFFE IDs), `operatorGroups` (verified corporate
groups), `targets` (named namespace/ServiceAccount pairs), Kubernetes token `audience`,
HTTPS `hookURL`, and `hookTokenFile` mounted in the gateway credentials Secret.
The chart grants gateway only TokenRequest on those named ServiceAccounts. Create
the target accounts and minimal Roles/RoleBindings separately in reviewed Git.
There is no automatic cluster-admin binding.

The PAM proxy submits the human's MFA token, its own client certificate, and JSON
`{"Target":"production-recovery","Ticket":"INC-123","Reason":"restore service"}`.
The human cannot call this endpoint directly. The hook receives `breakglass.request`
with unique ID, issuer/subject, ticket, target and expiry. It must obtain the bank's
approval, start session recording, and durably audit the request to SIEM before
returning `{"approved":true,"recording":true,"sessionID":"..."}`. After minting,
`breakglass.issued` must receive the same session acknowledgement before the proxy
receives the token. Hooks receive no credentials. Redirects, recorder failure,
audit failure, missing approval and excessive token lifetime fail closed.

The token expires within 600 seconds (five seconds of API-server clock tolerance).
Only the PAM proxy receives it; the proxy must prevent credential export, force all
session traffic through its recorder, terminate at expiry, and send end/termination
events to SIEM using the session ID. This is a vendor-neutral hook contract, not an
embedded CyberArk session recorder or a certified CyberArk connector. A hook which
lies about recording defeats the control and is outside the trust boundary.

## Verification and references

`go test ./internal/identity ./internal/pam ./internal/gateway/... ./internal/serverless/... ./tests/identity`
checks isolation, MFA denials, issuer-specific quota IDs, expiry, certificate-header
spoofing, recording failure and rendered security configuration. The `identity` CI
workflow runs real Keycloak SCIM and real OpenBao transit with disposable fixtures;
container workloads run only in CI. `tests/e2e/identity_auth.py --help` describes
the live stand probe for three authentication modes, tenant denial and optional
deterministic test-model usage parity. Never point it at another tenant's endpoint. K6/K7 acceptance thresholds and remaining bank
qualification checks are in `tests/scenarios/k-bank.md`.

Upstream references: [Keycloak 26.8 support status](https://www.keycloak.org/2026/10/keycloak-2680-released.html),
[Keycloak administration](https://www.keycloak.org/docs/26.8.1/server_admin/),
[config-cli 6.6](https://github.com/adorsys/keycloak-config-cli/releases/tag/v6.6.0),
[OpenBao KMIP](https://openbao.org/docs/2.6.x/configuration/seal/kmip/),
[OpenBao seal lifecycle](https://openbao.org/docs/concepts/seal/).

### Per-tenant bank custody and backup-safe retirement

Use `openbao.tenantInstances` when one tenant must be cryptographically retired
without destroying other tenants' data. Each entry creates a separate three-node
Raft release, PVCs, ServiceAccount and bank wrapping key. It is independent of the
optional shared `openbao.enabled` instance. Example:

```yaml
openbao:
  enabled: false
  tenantInstances:
    tenant-bank-blue:
      seal: transit
      sealKeyID: bank-blue-wrapping-key
      tlsSecret: bank-blue-bao-tls
      sealCredentialsSecret: bank-kms-client-files
      secretEnvironment:
        - {envName: BAO_ADDR, secretName: bank-blue-seal, secretKey: address}
        - {envName: BAO_TOKEN, secretName: bank-blue-seal, secretKey: token}
        - {envName: VAULT_TRANSIT_SEAL_MOUNT_PATH, secretName: bank-blue-seal, secretKey: mount}
        - {envName: BAO_CACERT, secretName: bank-blue-seal, secretKey: caPath}
```

The external transit service is operated by the bank; its own KMS/HSM custody and
backups stay outside platform recovery. `sealKeyID` selects the bank key for each
supported seal type. Tenant key IDs must be distinct, including from an explicitly
named shared-instance key. Environment overrides of the tenant seal type/key are
rejected. Different aliases of the same physical bank key cannot be detected by
Helm: the bank must bind each ID to a separate key and restrict its credential to
that key's encrypt/decrypt operations. Tenant credentials must not create, export,
restore or delete bank keys. Supply explicit Secret references for each tenant;
never reuse a broad bank administration credential.

Release names are deterministic: `cozyai-bao-<first-24-tenant-chars>-<8-char-SHA256>`.
The TLS certificate covers that Service and the per-release Raft peer names. Each
HelmRelease is labelled `ai.aenix.io/tenant`; inventory by that label rather than
reconstructing the name. `sealCredentialsSecret` may be empty for cloud workload
identity, but is required for KMIP. Point encryption consumers at the corresponding
tenant transit Service. Do not put unrelated tenants' KEKs into an isolated store.

Retirement order is mandatory:

1. Approve the tenant retirement in the bank change/PAM process; inventory all live
   OpenBao replicas, DEK caches, disaster-recovery copies and snapshot copies.
2. Stop consumers and all key-holding processes, including DR replicas. Remove
   their ability to restart through reviewed GitOps changes. Seal-only key revocation
   does not invalidate an already unsealed process's memory.
3. The bank destroys **all versions** of that tenant's external wrapping key and
   its recoverable copies. For cloud KMS with scheduled deletion, revocation is
   reversible until the provider's destruction period completes; do not report
   irreversible erasure before final destruction evidence exists.
4. Attempt to recover the original store and a known-good restored snapshot. Both
   must fail to unseal/decrypt. An unrelated tenant must still decrypt successfully.
   Recreating a key with the same name must not restore old key material.
5. Retain the bank destruction receipt, copy inventory, approvals and denial evidence
   in SIEM. Recovery shares cannot substitute for a destroyed external seal key.

`tests/identity/retirement_ci.py` exercises this sequence with real OpenBao Raft
snapshots and an independent bank transit service. It proves the snapshot was
readable before destroying its external key, then checks two copies, a surviving
tenant and same-name key recreation. It does not claim that a bank has destroyed
its own KMS backups: those remain under the bank's custody and evidence process.

The identity CI also runs real OIDC and signed SAML browser brokering against a
separate upstream Keycloak realm. The test applies the chart-rendered provider
and group mapper configurations, checks mandatory post-broker OTP (including
invalid OTP rejection), and exchanges a PKCE code for the mapped group and MFA
claim. Fixture users are prelinked by immutable upstream identifier and have no
initial platform group; production provisioning must likewise establish account
ownership rather than auto-linking unverified email addresses. This protocol
fixture does not certify a particular Entra, Okta or Ping deployment.

For a deployed PAM integration, run `python tests/e2e/identity_pam.py --help`
against a dedicated test target with an enrolled operator token and the PAM
proxy's client certificate. Supply a read-only Kubernetes probe URL authorized
by that target's ServiceAccount. The driver checks four denial cases, verifies
the minted credential against the real API, and bounds its lifetime to 605
seconds (600 seconds requested plus the handler's five-second tolerance).
It never prints or persists the credential. Match the emitted session ID and
ticket to the recorder's stored session and the SIEM's request/issuance receipts;
the driver cannot prove persistence inside a bank-owned recorder.
