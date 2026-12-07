import assert from 'node:assert/strict';
import { test } from 'node:test';
import { mkdtemp, writeFile, chmod, symlink, rm } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { pathToFileURL } from 'node:url';
import { validate, privateFile, connectionOptions } from './config.mjs';
import { fetchUpstream, verifyUpstream } from './fetch-upstream.mjs';

const fixture = () => ({ database: 'workbench-e2e-contract', endpoint: 'mongodb://localhost:55440',
  usernameFile: 'user', passwordFile: 'password', caFile: 'ca.crt' });

test('only a dedicated database and one option-free origin are accepted', () => {
  assert.equal(validate(fixture()).database, 'workbench-e2e-contract');
  for (const mutation of [
    { database: 'production' }, { database: 'workbench-e2e-../admin' },
    { endpoint: 'mongodb://user:password@host:27017' }, { endpoint: 'mongodb://host:27017/foreign' },
    { endpoint: 'mongodb://host:27017/?tls=false' }, { endpoint: 'mongodb+srv://host:27017' },
    { endpoint: 'mongodb://host:27017,other:27017' }, { endpoint: 'mongodb://host' },
    { extra: true }, { caFile: '' }, { passwordFile: 42 },
  ]) assert.throws(() => validate({ ...fixture(), ...mutation }));
  for (const invalid of [null, [], {}, 'config']) assert.throws(() => validate(invalid));
});

test('source download and import reject drift, missing files and oversized responses', async t => {
  const dir = await mkdtemp(join(tmpdir(), 'workbench-source-'));
  const url = pathToFileURL(dir + '/');
  try {
    await assert.rejects(verifyUpstream(url));
    for (const response of [new Response('changed source'), new Response('unavailable', { status: 404 }),
      new Response(new Uint8Array(65537))]) {
      const mocked = t.mock.method(globalThis, 'fetch', async () => response);
      await assert.rejects(fetchUpstream(url));
      assert.equal(mocked.mock.calls[0].arguments[1].redirect, 'error');
      mocked.mock.restore();
    }
    await writeFile(join(dir, 'message.ts'), 'changed source', { mode: 0o600 });
    await assert.rejects(verifyUpstream(url), /digest mismatch/);
  } finally { await rm(dir, { recursive: true, force: true }); }
});

test('private files and TLS cannot be weakened through configuration', async () => {
  const dir = await mkdtemp(join(tmpdir(), 'workbench-contract-'));
  try {
    const path = join(dir, 'user');
    await writeFile(path, 'fixture-user', { mode: 0o600 });
    assert.equal(await privateFile(path, 256), 'fixture-user');
    await assert.rejects(privateFile(path, 2));
    await assert.rejects(privateFile(dir, 256));
    await symlink(path, join(dir, 'link'));
    await assert.rejects(privateFile(join(dir, 'link'), 256));
    const config = { ...fixture(), usernameFile: path, passwordFile: path };
    const options = await connectionOptions(config);
    assert.equal(options.tls, true);
    assert.equal(options.tlsAllowInvalidCertificates, false);
    assert.equal(options.tlsAllowInvalidHostnames, false);
    assert.equal(options.authMechanism, 'SCRAM-SHA-256');
    assert.equal(options.retryWrites, false);
    assert.equal(options.directConnection, true);
    assert.equal(options.socketTimeoutMS, 10000);
    await chmod(path, 0o644);
    await assert.rejects(privateFile(path, 256));
    await chmod(path, 0o600);
    await writeFile(path, 'invalid credential');
    await assert.rejects(connectionOptions(config));
  } finally { await rm(dir, { recursive: true, force: true }); }
});
