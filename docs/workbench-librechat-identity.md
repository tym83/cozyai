# LibreChat gateway and identity profile

This is a **configuration and contract-testing component**, not a deployed chat
service. LibreChat persistence, encrypted/current-ACL history, shared session
storage and full login-to-gateway integration are still release gates. Do not
mount this profile into an otherwise stock LibreChat and assume its history is
protected. The profile does not turn off database message persistence.

`images/workbench-librechat/profile.mjs` builds the provider-owned portion of
configuration for LibreChat commit `d4e85d2205c78413ee27d631d7e3b7313556f21d`.
The JSON renderer reads at most 32 KiB on stdin and emits a bundle containing
`revision`, native `config`, and non-secret `environment` entries:

```sh
node images/workbench-librechat/render.mjs < profile.json > generated-profile.json
```

Example input (no credentials):

```json
{
  "tenant": "tenant-bank",
  "gatewayOrigin": "https://ai.example.com",
  "chatOrigin": "https://chat-bank.example.com",
  "sessionStoreOrigin": "rediss://valkey-bank.example.com:6379",
  "issuer": "https://id.example.com/realms/bank",
  "clientID": "bank-chat",
  "audience": "cozyai-gateway",
  "requiredRole": "chat-user",
  "models": ["approved-chat"]
}
```

The native configuration uses a fixed HTTPS gateway `/v1` base and static
`X-Tenant`, an explicit 1–64-entry model list with discovery disabled, and
`Authorization: Bearer {{LIBRECHAT_OPENID_ACCESS_TOKEN}}`. Its `apiKey` is the
literal non-credential `cozyai-no-shared-credential`: it is neither a gateway API
key nor a JWT. An absent user token must not fall back to a privileged app key.
The profile admits no extra keys, user-provided URL/key or custom header map.
Titles, activity/phase/reasoning labels, browser telemetry and search are disabled;
these settings avoid extra model calls and unprotected search copies, but do not
implement history encryption or disable every LibreChat persistence path.

The environment selects the custom endpoint, Keycloak code flow with PKCE,
access-token realm-role admission, a distinct gateway audience, and 840000 ms
session/reuse limits with Secure cookies. Password/passkey login, local registration,
email changes and generic role sync are disabled; social registration permits
Keycloak users after upstream role admission. Secret values are deliberately
absent. The deployment must supply separately managed OpenBao/Secret-backed OIDC
client/session, application JWT and storage encryption credentials plus its
qualified DocumentDB/session-store connection. Configuration must remain GitOps-owned.

The profile requires a single TLS Valkey origin without credentials, database path
or query overrides. `USE_REDIS=true` prevents the upstream session factory from
choosing process-local memory; `REDIS_KEY_PREFIX` is fixed per organization.
Supply a dedicated Valkey ACL username/password through Secrets, with keys limited
to this deployment prefix; a prefix alone is not an authorization boundary. Mount
the organization CA at `/etc/cozyai/session-ca/ca.crt` and verify it exists and is
readable before startup: the upstream CA loader otherwise falls back to system
trust. Cluster mode, offline command queuing and Redis-backed content streams are
disabled; connection timeout is 3 seconds and retries are limited to 3 attempts.
This does not encrypt session values or qualify multi-replica refresh/failover.

Configure Keycloak to put the gateway audience and organization groups in **access
tokens**, not chat ID tokens; set access-token lifetime to at most 840 seconds.
The required realm role only gates chat login: gateway tenant membership, verified
issuer/audience/signature/expiry, guardrails and per-user metering remain authoritative.
No `X-User` or Mongo user ID substitutes for the bearer subject. A session-reuse
setting alone does not prove revocation within 15 minutes: refresh delivery,
shared-session behavior and gateway enforcement need end-to-end acceptance.

## Executable evidence

Run only in the builder/CI with Node 24.12.0:

```sh
npm ci --prefix tests/e2e/librechat --ignore-scripts --no-audit --no-fund
node --test images/workbench-librechat/profile.test.mjs
node tests/e2e/librechat/fetch-upstream.mjs
node --test tests/e2e/librechat/identity.test.mjs
```

The contract fetches pinned OIDC/expiry, final header/environment resolvers,
their provider/MCP helpers and the MIT license, verifies SHA-256 before import,
and uses integrity-locked npm dependencies.
It executes the original token helper functions; only the logging sink is replaced
with a collector. Tests cover two users, token rotation, the 30-second freshness
buffer, access/ID distinction, missing contexts and absence of token values in
captured logs. Changed, oversized and nonprivate source files fail verification.
The original final `resolveConfigHeaders` path also runs with alternating users,
fresh configurations after token rotation, expired/missing credentials and a
second-order environment-expansion canary. Missing OpenID credentials raise 401;
non-OpenID contexts omit the credential header. The constant organization header
is not replaced by a caller tenant. Within-request resolution is idempotent.
The provider test barrel uses original exports; only the complete dependency-free
`isEphemeralAgentId` export is selected from the hash-verified parser module to
avoid loading unrelated UI/schema dependencies. No resolver logic is replaced.

Resolved configurations contain credentials and must never be cached or shared
across users or requests: the upstream resolver deliberately treats an already
resolved map as final. Tests use fresh deep copies for each request and refresh;
they do not yet qualify the full application's configuration lifecycle or SDK
transport. These helpers decode already-trusted token context; they are **not JWT
signature verification**, the callback or complete refresh coordinator. Missing
expiry metadata is not made authoritative by these tests. An omitted header also
does not establish SDK fallback behavior; the profile's non-credential API-key
sentinel must still be rejected by the real gateway in integration acceptance.

`tests/e2e/workbench_chat_sso.py` observes a deployed disposable fixture's initial
SSO redirect. It makes two fresh HTTPS GETs to `/oauth/openid` within 60 seconds,
uses an explicit CA and no ambient proxy, and follows **zero** redirects. Each
must return 302 to the configured realm authorization endpoint, `response_type=code`,
S256 with a canonical 43-character challenge, exact client/callback/scopes, bounded
state, and one Secure/HttpOnly/host-only `connect.sid` cookie with a lifetime of
at most 900 seconds relative to the response Date. State, challenge and cookie
must differ between attempts. Tokens, cookies and URLs are absent from receipts.

Supply a private 0600 JSON config:

```json
{
  "fixture": "workbench-e2e-chat",
  "chat_origin": "https://chat-fixture.example.com",
  "issuer": "https://id.example.com/realms/bank",
  "client_id": "bank-chat",
  "ca_file": "/private/organization-ca.pem"
}
```

Run `python3 tests/e2e/workbench_chat_sso.py --config /private/chat-sso.json` on the
stand/builder. The observer creates only unauthenticated authorization sessions;
it supplies no passwords, follows no IdP redirects and completes zero logins.
Live execution remains NOT RUN without the AppCluster fixture. A passing redirect
check cannot substitute for callback validation, logout/revocation, account
provisioning, actual per-user gateway usage or saved-content access controls.

Source contracts: [custom endpoint initialization](https://github.com/LibreChat-AI/LibreChat/blob/d4e85d2205c78413ee27d631d7e3b7313556f21d/packages/api/src/endpoints/custom/initialize.ts),
[token helpers](https://github.com/LibreChat-AI/LibreChat/blob/d4e85d2205c78413ee27d631d7e3b7313556f21d/packages/api/src/utils/oidc.ts),
[header resolution](https://github.com/LibreChat-AI/LibreChat/blob/d4e85d2205c78413ee27d631d7e3b7313556f21d/packages/api/src/utils/env.ts),
[OpenID session setup](https://github.com/LibreChat-AI/LibreChat/blob/d4e85d2205c78413ee27d631d7e3b7313556f21d/api/server/socialLogins.js).
