import assert from 'node:assert/strict';
import test from 'node:test';
import { buildProfile, accessTokenTemplate, noCredential } from './profile.mjs';

export function fixture() {
  return { tenant: 'tenant-bank', gatewayOrigin: 'https://gateway.example', chatOrigin: 'https://chat.example',
    sessionStoreOrigin: 'rediss://valkey.example:6379',
    issuer: 'https://id.example/realms/bank', clientID: 'bank-chat', audience: 'cozyai-gateway',
    requiredRole: 'chat-user', models: ['approved-chat', 'approved-second'] };
}

test('fixed destination and tenant, per-request access token, no shared credential or discovery', () => {
  const input = fixture();
  const result = buildProfile(input);
  const endpoint = result.config.endpoints.custom[0];
  assert.equal(endpoint.baseURL, 'https://gateway.example/v1');
  assert.deepEqual(endpoint.headers, { Authorization: `Bearer ${accessTokenTemplate}`, 'X-Tenant': 'tenant-bank' });
  assert.equal(endpoint.apiKey, noCredential);
  assert.equal(endpoint.models.fetch, false);
  assert.equal(endpoint.titleConvo, false);
  assert.equal(endpoint.activityLabel, false);
  assert.equal(endpoint.activityPhaseLabel, false);
  assert.equal(endpoint.reasoningLabel, false);
  assert.equal(result.environment.OPENID_USE_PKCE, 'true');
  assert.equal(result.environment.OPENID_REQUIRED_ROLE_PARAMETER_PATH, 'realm_access.roles');
  assert.equal(result.environment.OPENID_REQUIRED_ROLE_TOKEN_KIND, 'access');
  assert.equal(result.environment.OPENID_REUSE_MAX_SESSION_AGE_MS, '840000');
  assert.equal(result.environment.SESSION_EXPIRY, '840000');
  assert.equal(result.environment.SESSION_COOKIE_SECURE, 'true');
  assert.equal(result.environment.USE_REDIS, 'true');
  assert.equal(result.environment.REDIS_URI, 'rediss://valkey.example:6379');
  assert.equal(result.environment.REDIS_CA, '/etc/cozyai/session-ca/ca.crt');
  assert.equal(result.environment.REDIS_KEY_PREFIX, 'cozyai:tenant-bank:chat');
  assert.equal(result.environment.REDIS_ENABLE_OFFLINE_QUEUE, 'false');
  assert.equal(result.environment.USE_REDIS_STREAMS, 'false');
  assert.equal(buildProfile({ ...fixture(), sessionStoreOrigin: 'rediss://valkey.example:443/' }).environment.REDIS_URI,
    'rediss://valkey.example:443');
  assert.notEqual(buildProfile({ ...fixture(), tenant: 'tenant-other' }).environment.REDIS_KEY_PREFIX,
    result.environment.REDIS_KEY_PREFIX);
  assert.equal(result.environment.ALLOW_EMAIL_LOGIN_OVERRIDE, 'false');
  assert.equal(result.environment.OPENID_ADMIN_ROLE, '');
  input.models[0] = 'changed';
  assert.equal(endpoint.models.default[0], 'approved-chat');
  assert.equal(JSON.stringify(result).includes('ID_TOKEN'), false);
  for (const key of ['OPENID_CLIENT_SECRET', 'OPENID_SESSION_SECRET', 'JWT_SECRET', 'JWT_REFRESH_SECRET', 'MONGO_URI', 'REDIS_USERNAME', 'REDIS_PASSWORD']) {
    assert.equal(Object.hasOwn(result.environment, key), false);
  }
});

test('unsafe and ambiguous inputs fail closed before a profile can be published', () => {
  const cases = [
    ['tenant', 'tenant-bank\r\nX-Tenant: other'], ['tenant', '{{LIBRECHAT_BODY_TENANT}}'],
    ['gatewayOrigin', 'http://gateway.example'], ['gatewayOrigin', 'https://secret:password@gateway.example'],
    ['gatewayOrigin', 'https://gateway.example/v1'], ['gatewayOrigin', 'https://gateway.example/a/..'],
    ['gatewayOrigin', 'https://gateway.example?override=1'], ['gatewayOrigin', 'https://gateway.example/#fragment'],
    ['gatewayOrigin', 'https://${DESTINATION}'], ['gatewayOrigin', 'https://gateway.example\\evil'],
    ['chatOrigin', 'https://gateway.example:443/'], ['issuer', 'https://id.example/not-keycloak'],
    ['issuer', 'https://id.example/realms/bank%2fother'], ['issuer', 'https://id.example/realms/'],
    ['audience', 'bank-chat'], ['audience', 'gateway,other'], ['clientID', 'USER_PROVIDED\n'],
    ['requiredRole', '*'], ['models', []], ['models', ['same', 'same']], ['models', ['${MODEL}']],
    ['models', Array.from({ length: 65 }, (_, i) => `m${i}`)], ['apiKey', 'shared-secret'],
    ['headers', { Authorization: 'Bearer shared' }], ['OPENID_CLIENT_SECRET', 'secret'],
    ['sessionStoreOrigin', 'redis://valkey.example:6379'], ['sessionStoreOrigin', 'rediss://user:secret@valkey.example:6379'],
    ['sessionStoreOrigin', 'rediss://valkey.example:6379/1'], ['sessionStoreOrigin', 'rediss://valkey.example:6379?tls=false'],
    ['sessionStoreOrigin', 'rediss://valkey.example,other:6379'],
  ];
  for (const [key, value] of cases) {
    assert.throws(() => buildProfile({ ...fixture(), [key]: value }), undefined, key);
  }
  for (const input of [null, [], {}, { ...fixture(), issuer: undefined }]) assert.throws(() => buildProfile(input));
});

test('renderer bounds stdin and never echoes rejected credentials', async () => {
  const { spawnSync } = await import('node:child_process');
  const script = new URL('./render.mjs', import.meta.url);
  const valid = spawnSync(process.execPath, [script.pathname], {input: JSON.stringify(fixture()), encoding: 'utf8', timeout: 5000});
  assert.equal(valid.status, 0);
  assert.deepEqual(JSON.parse(valid.stdout), buildProfile(fixture()));
  for (const input of ['invalid secret-value', 'x'.repeat(32769), JSON.stringify({...fixture(), apiKey: 'secret-value'})]) {
    const result = spawnSync(process.execPath, [script.pathname], {input, encoding: 'utf8', timeout: 5000});
    assert.equal(result.status, 1);
    assert.equal(result.stdout, '');
    assert.equal(result.stderr, 'Invalid workbench LibreChat profile\n');
  }
});
