import assert from 'node:assert/strict';
import test from 'node:test';
import jwt from 'jsonwebtoken';
import { files, verifyUpstream } from './fetch-upstream.mjs';
import { buildProfile, noCredential } from '../../../images/workbench-librechat/profile.mjs';
import { events } from './logger.mjs';
await verifyUpstream();
// Register explicit dependency mappings only after every source is verified.
await import('./loader.mjs');
const oidc = await import('./upstream/oidc.ts');
const { resolveConfigHeaders } = await import('./upstream/headers.ts');
const { OPENID_EXPIRY_BUFFER_SECONDS: buffer } = await import('./upstream/expiry.ts');
const now = Math.floor(Date.now() / 1000);
const profile = buildProfile({ tenant: 'tenant-bank', gatewayOrigin: 'https://gateway.example',
  sessionStoreOrigin: 'rediss://valkey.example:6379',
  chatOrigin: 'https://chat.example', issuer: 'https://id.example/realms/bank', clientID: 'bank-chat',
  audience: 'cozyai-gateway', requiredRole: 'chat-user', models: ['approved-chat'] });
const template = profile.config.endpoints.custom[0].headers.Authorization;
function user(subject, exp = now + 600) {
  return { id: `local-${subject}`, provider: 'openid', openidId: subject,
    federatedTokens: {
      access_token: jwt.sign({ sub: subject, aud: 'cozyai-gateway', exp, scope: 'openid' }, 'public-fixture', {header: {typ: 'at+jwt'}}),
      id_token: jwt.sign({ sub: subject, aud: 'bank-chat', exp }, 'public-id-fixture'),
      refresh_token: `public-refresh-${subject}`, expires_at: exp,
    } };
}

function config() {
  return { configuration: { defaultHeaders: structuredClone(profile.config.endpoints.custom[0].headers) } };
}

test('native final header resolution keeps fresh request configurations isolated and reuse idempotent', () => {
  const alice = user('alice');
  const bob = user('bob');
  const original = JSON.stringify(profile);
  const saved = [];
  for (const caller of [alice, bob, alice, bob]) {
    const llmConfig = config();
    resolveConfigHeaders({ llmConfig, user: caller, tenantId: 'untrusted-tenant' });
    assert.deepEqual(llmConfig.configuration.defaultHeaders, {
      Authorization: `Bearer ${caller.federatedTokens.access_token}`, 'X-Tenant': 'tenant-bank',
    });
    const resolved = llmConfig.configuration.defaultHeaders;
    resolveConfigHeaders({ llmConfig, user: caller });
    assert.equal(llmConfig.configuration.defaultHeaders, resolved);
    saved.push({ llmConfig, token: caller.federatedTokens.access_token });
  }
  alice.federatedTokens = user('alice', now + 700).federatedTokens;
  const rotated = config();
  resolveConfigHeaders({ llmConfig: rotated, user: alice });
  assert.equal(rotated.configuration.defaultHeaders.Authorization, `Bearer ${alice.federatedTokens.access_token}`);
  for (const { llmConfig, token } of saved) {
    assert.equal(llmConfig.configuration.defaultHeaders.Authorization, `Bearer ${token}`);
  }
  assert.equal(JSON.stringify(profile), original);
});

test('native final header resolution fails expired OpenID credentials and omits absent credentials', () => {
  for (const caller of [user('alice', now - 1), user('alice', now + buffer),
    { id: 'local-alice', provider: 'openid', openidId: 'alice' }]) {
    assert.throws(() => resolveConfigHeaders({ llmConfig: config(), user: caller }),
      error => error.statusCode === 401);
  }
  for (const caller of [undefined, { id: 'local', provider: 'local' }]) {
    const llmConfig = config();
    resolveConfigHeaders({ llmConfig, user: caller });
    assert.deepEqual(llmConfig.configuration.defaultHeaders, { 'X-Tenant': 'tenant-bank' });
  }
});

test('native header resolution does not recursively expand user values into environment secrets', () => {
  process.env.WORKBENCH_PUBLIC_ENV_CANARY = 'public-environment-value';
  try {
    const caller = user('alice');
    caller.name = '${WORKBENCH_PUBLIC_ENV_CANARY}';
    const llmConfig = config();
    llmConfig.configuration.defaultHeaders['X-Test-User'] = '{{LIBRECHAT_USER_NAME}}';
    resolveConfigHeaders({ llmConfig, user: caller });
    const once = JSON.stringify(llmConfig);
    assert.equal(once.includes('public-environment-value'), false);
    resolveConfigHeaders({ llmConfig, user: caller });
    assert.equal(JSON.stringify(llmConfig), once);
    const logs = JSON.stringify(events);
    for (const key of ['access_token', 'id_token', 'refresh_token']) {
      assert.equal(logs.includes(caller.federatedTokens[key]), false);
    }
  } finally { delete process.env.WORKBENCH_PUBLIC_ENV_CANARY; }
});

test('two users and token rotation resolve independently without emitting refresh or ID tokens', () => {
  const alice = user('alice');
  const bob = user('bob');
  for (const caller of [alice, bob, alice, bob]) {
    const info = oidc.extractOpenIDTokenInfo(caller);
    assert.equal(oidc.isOpenIDTokenValid(info), true);
    const header = oidc.processOpenIDPlaceholders(template, info);
    assert.equal(header, `Bearer ${caller.federatedTokens.access_token}`);
    assert.equal(header.includes(caller.federatedTokens.id_token), false);
    assert.equal(header.includes(caller.federatedTokens.refresh_token), false);
  }
  alice.openidTokens = { ...alice.federatedTokens };
  alice.federatedTokens = user('alice', now + 700).federatedTokens;
  assert.notEqual(alice.openidTokens.access_token, alice.federatedTokens.access_token);
  assert.equal(oidc.processOpenIDPlaceholders(template, oidc.extractOpenIDTokenInfo(alice)),
    `Bearer ${alice.federatedTokens.access_token}`);
  const logs = JSON.stringify(events);
  for (const caller of [alice, bob]) {
    for (const key of ['access_token', 'id_token', 'refresh_token']) assert.equal(logs.includes(caller.federatedTokens[key]), false);
  }
});

test('upstream freshness rejects expired/buffer-window access tokens and non-OpenID contexts', () => {
  for (const exp of [now - 1, now, now + buffer]) {
    assert.equal(oidc.isOpenIDTokenValid(oidc.extractOpenIDTokenInfo(user('alice', exp))), false);
  }
  assert.equal(oidc.extractOpenIDTokenInfo(null), null);
  assert.equal(oidc.extractOpenIDTokenInfo({ id: 'local', provider: 'local' }), null);
  assert.equal(oidc.isOpenIDTokenValid(oidc.extractOpenIDTokenInfo({ provider: 'openid', openidId: 'alice' })), false);
  assert.equal(oidc.processOpenIDPlaceholders(template, null), template);
  assert.equal(jwt.decode(noCredential), null);
});

test('resource access tokens remain distinct from chat ID tokens', () => {
  const caller = user('alice');
  const audiences = { clientId: 'bank-chat', resources: new Set(['cozyai-gateway']) };
  assert.equal(oidc.isAccessTokenJwt(caller.federatedTokens.access_token, jwt.decode(caller.federatedTokens.access_token), audiences), true);
  assert.equal(oidc.isAccessTokenJwt(caller.federatedTokens.id_token, jwt.decode(caller.federatedTokens.id_token), audiences), false);
  const idWithScope = jwt.sign({ aud: 'bank-chat', scope: 'openid', exp: now + 600 }, 'public-fixture');
  assert.equal(oidc.isAccessTokenJwt(idWithScope, jwt.decode(idWithScope), audiences), false);
  const expired = oidc.extractOpenIDTokenInfo(user('alice', now - 1));
  assert.throws(() => oidc.processOpenIDPlaceholders('{{LIBRECHAT_OPENID_ID_TOKEN}}', expired),
    error => error.statusCode === 401);
});

test('changed, oversized or nonprivate pinned source is rejected before import', async () => {
  const { mkdtemp, readFile, writeFile, rm, chmod } = await import('node:fs/promises');
  const { tmpdir } = await import('node:os');
  const { pathToFileURL } = await import('node:url');
  const { join } = await import('node:path');
  const path = await mkdtemp(join(tmpdir(), 'workbench-librechat-'));
  const root = pathToFileURL(`${path}/`);
  try {
    for (const name of Object.keys(files)) {
      await writeFile(new URL(name, root), await readFile(new URL(`./upstream/${name}`, import.meta.url)), {mode: 0o600});
    }
    await verifyUpstream(root);
    const target = new URL('oidc.ts', root);
    await chmod(target, 0o644);
    await assert.rejects(verifyUpstream(root));
    await chmod(target, 0o600);
    await writeFile(target, 'changed');
    await assert.rejects(verifyUpstream(root));
    await writeFile(target, 'x'.repeat(65537));
    await assert.rejects(verifyUpstream(root));
  } finally { await rm(path, {recursive: true, force: true}); }
});
