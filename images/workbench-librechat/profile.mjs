/** Build the GitOps-owned gateway/SSO portion of a LibreChat configuration.
 * This does not deploy LibreChat or authorize plaintext history persistence.
 */
export const revision = 'd4e85d2205c78413ee27d631d7e3b7313556f21d';
export const noCredential = 'cozyai-no-shared-credential';
export const accessTokenTemplate = '{{LIBRECHAT_OPENID_ACCESS_TOKEN}}';

function https(value, issuer = false) {
  if (typeof value !== 'string' || value.length > 2048 || /[\s${}\\]/u.test(value)) {
    throw new Error('invalid HTTPS configuration');
  }
  if (!issuer && !/^https:\/\/[^/?#]+\/?$/u.test(value)) throw new Error('HTTPS origin required');
  let url;
  try { url = new URL(value); } catch { throw new Error('invalid HTTPS configuration'); }
  if (url.protocol !== 'https:' || !url.hostname || url.username || url.password
      || url.search || url.hash || (!issuer && url.pathname !== '/')) {
    throw new Error('HTTPS origin required');
  }
  return issuer ? url.href.replace(/\/$/u, '') : url.origin;
}

export function buildProfile(input) {
  const keys = ['tenant', 'gatewayOrigin', 'chatOrigin', 'sessionStoreOrigin', 'issuer', 'clientID', 'audience', 'requiredRole', 'models'];
  if (!input || typeof input !== 'object' || Array.isArray(input)
      || Object.keys(input).length !== keys.length || keys.some(key => !Object.hasOwn(input, key))) {
    throw new Error('closed workbench profile required');
  }
  if (typeof input.tenant !== 'string' || !/^tenant-[a-z0-9](?:[-a-z0-9]{0,54}[a-z0-9])?$/u.test(input.tenant)) {
    throw new Error('organization namespace required');
  }
  for (const key of ['clientID', 'audience', 'requiredRole']) {
    if (typeof input[key] !== 'string' || !/^[A-Za-z0-9][A-Za-z0-9._:/-]{0,199}$/u.test(input[key])) {
      throw new Error('explicit bounded identity configuration required');
    }
  }
  if (input.clientID === input.audience) throw new Error('gateway audience must differ from chat client');
  if (!Array.isArray(input.models) || input.models.length < 1 || input.models.length > 64
      || new Set(input.models).size !== input.models.length
      || input.models.some(model => typeof model !== 'string' || !/^[A-Za-z0-9][A-Za-z0-9._:/-]{0,199}$/u.test(model))) {
    throw new Error('explicit unique model list required');
  }
  const gateway = https(input.gatewayOrigin);
  const chat = https(input.chatOrigin);
  if (typeof input.sessionStoreOrigin !== 'string' || !input.sessionStoreOrigin.startsWith('rediss://')
      || input.sessionStoreOrigin.includes(',')) {
    throw new Error('TLS session store required');
  }
  https(input.sessionStoreOrigin.replace(/^rediss:/u, 'https:'));
  // Keep the original scheme's port: HTTPS normalization would remove :443.
  const sessionStore = `rediss://${new URL(input.sessionStoreOrigin).host}`;
  if (gateway === chat) throw new Error('distinct gateway and chat origins required');
  const issuer = https(input.issuer, true);
  if (!/^\/realms\/[A-Za-z0-9][A-Za-z0-9._-]{0,127}$/u.test(new URL(issuer).pathname)) {
    throw new Error('Keycloak realm issuer required');
  }
  return {
    revision,
    config: {
      version: '1.3.19', cache: false,
      telemetry: { rum: { enabled: false, sessionReplay: { enabled: false } } },
      endpoints: { custom: [{
        name: 'cozyai', apiKey: noCredential, baseURL: `${gateway}/v1`,
        headers: { Authorization: `Bearer ${accessTokenTemplate}`, 'X-Tenant': input.tenant },
        models: { default: [...input.models], fetch: false },
        titleConvo: false, activityLabel: false, activityPhaseLabel: false, reasoningLabel: false,
        modelDisplayLabel: 'CozyAI',
      }] },
    },
    environment: {
      ENDPOINTS: 'custom', DOMAIN_CLIENT: chat, DOMAIN_SERVER: chat,
      USE_REDIS: 'true', USE_REDIS_CLUSTER: 'false', USE_REDIS_STREAMS: 'false',
      REDIS_URI: sessionStore, REDIS_CA: '/etc/cozyai/session-ca/ca.crt',
      REDIS_KEY_PREFIX: `cozyai:${input.tenant}:chat`,
      REDIS_KEY_PREFIX_VAR: '', REDIS_ENABLE_OFFLINE_QUEUE: 'false',
      REDIS_CONNECT_TIMEOUT: '3000', REDIS_RETRY_MAX_ATTEMPTS: '3',
      OPENID_CLIENT_ID: input.clientID, OPENID_ISSUER: issuer,
      OPENID_AUDIENCE: input.audience, OPENID_REFRESH_AUDIENCE: input.audience,
      OPENID_SCOPE: 'openid profile email', OPENID_CALLBACK_URL: '/oauth/openid/callback',
      OPENID_USE_PKCE: 'true', OPENID_REUSE_TOKENS: 'true', OPENID_AUTO_REDIRECT: 'true',
      OPENID_REUSE_MAX_SESSION_AGE_MS: '840000',
      SESSION_EXPIRY: '840000', SESSION_COOKIE_SECURE: 'true',
      OPENID_REQUIRED_ROLE: input.requiredRole, OPENID_REQUIRED_ROLE_TOKEN_KIND: 'access',
      OPENID_REQUIRED_ROLE_PARAMETER_PATH: 'realm_access.roles',
      OPENID_ROLE_SYNC_ENABLED: 'false', OPENID_ROLE_SYNC_API_ENABLED: 'false',
      OPENID_ADMIN_ROLE: '',
      ALLOW_EMAIL_LOGIN: 'false', ALLOW_EMAIL_LOGIN_OVERRIDE: 'false', ALLOW_REGISTRATION: 'false',
      ALLOW_SOCIAL_LOGIN: 'true', ALLOW_SOCIAL_REGISTRATION: 'true',
      ALLOW_PASSWORD_RESET: 'false', ALLOW_PASSKEY_LOGIN: 'false',
      ALLOW_EMAIL_CHANGE: 'false', ALLOW_ACCOUNT_DELETION: 'false',
      SEARCH: 'false', DEBUG_LOGGING: 'false', DEBUG_CONSOLE: 'false',
      DEBUG_OPENAI: 'false', AGENT_DEBUG_LOGGING: 'false',
    },
  };
}
