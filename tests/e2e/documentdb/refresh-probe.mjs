import assert from 'node:assert/strict';
import { randomUUID } from 'node:crypto';
import { setTimeout as delay } from 'node:timers/promises';
import { privateFile, connectionOptions } from './config.mjs';
import { verifyUpstream, revision } from './fetch-upstream.mjs';
let phase = 'configuration';

async function exercise(config) {
  const options = await connectionOptions(config);
  phase = 'source_verification';
  await verifyUpstream();
  const { events } = await import('./refresh-loader.mjs');
  const { default: mongoose } = await import('mongoose');
  assert.equal(mongoose.version, '8.24.9');
  const { default: schema } = await import('./upstream/refresh-schema.ts');
  const { createOpenIDRefreshFlightMethods } = await import('./upstream/refresh-methods.ts');
  const instances = [new mongoose.Mongoose(), new mongoose.Mongoose()];
  const collection = `wb_refresh_${randomUUID().replaceAll('-', '')}`;
  const later = (ms = 300000) => new Date(Date.now() + ms);
  const data = (key, ownerId) => ({ key, ownerId, lockExpiresAt: later(), expiresAt: later() });
  let model;
  try {
    phase = 'connect';
    await Promise.all(instances.map(instance => instance.connect(config.endpoint, options)));
    const models = instances.map(instance => instance.model('OpenIDRefreshFlight', schema.clone(), collection));
    model = models[0];
    await model.createCollection();
    const [a, b] = instances.map(createOpenIDRefreshFlightMethods);
    phase = 'concurrent_acquire';
    // Independent connections and methods factories emulate separate workers,
    // including their concurrent first-use index initialization.
    const acquired = await Promise.all([
      a.acquireOpenIDRefreshFlight(data('same-session', 'worker-a')),
      b.acquireOpenIDRefreshFlight(data('same-session', 'worker-b')),
    ]);
    assert.equal(acquired.filter(result => result.acquired).length, 1);
    const ownerId = acquired.find(result => result.acquired).flight.ownerId;
    assert.ok(acquired.every(result => result.flight.ownerId === ownerId));
    assert.equal(await model.countDocuments({ key: 'same-session' }), 1);
    const indexes = await model.listIndexes();
    assert.ok(indexes.some(index => index.key.key === 1 && index.unique));
    assert.ok(indexes.some(index => index.key.expiresAt === 1 && index.expireAfterSeconds === 0));

    phase = 'owner_fencing';
    const ciphertext = 'public-fixture-opaque-result';
    const complete = owner => ({ key: 'same-session', ownerId: owner, encryptedResult: ciphertext, expiresAt: later() });
    assert.equal(await a.completeOpenIDRefreshFlight(complete('intruder')), null);
    assert.equal(await b.renewOpenIDRefreshFlight(data('same-session', 'intruder')), null);
    assert.ok(await a.renewOpenIDRefreshFlight(data('same-session', ownerId)));
    // Expire the lease deterministically without sleeping or relying on TTL jobs.
    await model.updateOne({ key: 'same-session' }, { $set: { lockExpiresAt: later(-1000) } });
    const replacement = await b.acquireOpenIDRefreshFlight(data('same-session', 'replacement'));
    assert.equal(replacement.acquired, true);
    assert.equal(await a.completeOpenIDRefreshFlight(complete(ownerId)), null);
    assert.equal(await a.failOpenIDRefreshFlight({ ...data('same-session', ownerId), errorMessage: 'fixture' }), null);
    assert.equal((await b.completeOpenIDRefreshFlight(complete('replacement'))).status, 'completed');
    assert.equal((await a.findOpenIDRefreshFlight({ key: 'same-session' })).encryptedResult, ciphertext);
    assert.equal((await a.acquireOpenIDRefreshFlight(data('same-session', 'late'))).acquired, false);

    phase = 'delivery_logout';
    const delivery = id => ({ key: 'same-session', ownerId: 'replacement', deliveryId: id, deliveryExpiresAt: later(10000) });
    const deliveries = await Promise.all([
      a.claimOpenIDRefreshFlightDelivery(delivery('delivery-a')),
      b.claimOpenIDRefreshFlightDelivery(delivery('delivery-b')),
    ]);
    assert.equal(deliveries.filter(Boolean).length, 1);
    const deliveryId = deliveries.find(Boolean).deliveryId;
    assert.equal(await a.releaseOpenIDRefreshFlightDelivery(delivery('wrong-delivery')), null);
    const revocationStarted = performance.now();
    const revoking = b.revokeOpenIDRefreshFlight({ key: 'same-session', expiresAt: later() });
    // Observe the durable revocation request, then release the in-flight delivery.
    // No new claimant may pass after that request becomes visible.
    try {
      for (;;) {
        const current = await a.findOpenIDRefreshFlight({ key: 'same-session' });
        if (current.revocationRequestedAt) break;
        assert.ok(performance.now() - revocationStarted < 5000);
        await delay(20);
      }
      assert.equal(await a.claimOpenIDRefreshFlightDelivery(delivery('after-logout')), null);
      assert.equal((await a.releaseOpenIDRefreshFlightDelivery(delivery(deliveryId))).status, 'revoked');
    } finally { await revoking; }
    assert.ok(performance.now() - revocationStarted < 5000);
    assert.equal((await a.findOpenIDRefreshFlight({ key: 'same-session' })).status, 'revoked');
    assert.equal((await a.acquireOpenIDRefreshFlight(data('same-session', 'after-logout'))).acquired, false);
    assert.equal(await b.completeOpenIDRefreshFlight(complete('replacement')), null);
    assert.equal(await b.claimOpenIDRefreshFlightDelivery(delivery('after-revocation')), null);

    phase = 'synthetic_delivery_and_logout_tombstone';
    const synthetic = { key: 'cached-session', ownerId: 'cache-worker',
      deliveryId: 'cache-delivery', deliveryExpiresAt: later(10000), createdAt: new Date() };
    const claimed = await a.claimOpenIDRefreshFlightDelivery(synthetic);
    assert.equal(claimed.status, 'completed');
    assert.equal(claimed.encryptedResult, undefined);
    assert.equal(await b.claimOpenIDRefreshFlightDelivery({ ...synthetic, deliveryId: 'cache-contender' }), null);
    await model.updateOne({ key: synthetic.key }, { $set: { deliveryExpiresAt: later(-1000) } });
    const taken = { ...synthetic, deliveryId: 'new-delivery' };
    assert.equal((await b.claimOpenIDRefreshFlightDelivery(taken)).deliveryId, taken.deliveryId);
    assert.equal(await a.releaseOpenIDRefreshFlightDelivery(synthetic), null);
    assert.equal(await b.releaseOpenIDRefreshFlightDelivery(taken), null);
    assert.equal(await model.countDocuments({ key: synthetic.key }), 0);
    assert.equal((await b.revokeOpenIDRefreshFlight({ key: 'logout-before-refresh', expiresAt: later() })).status, 'revoked');
    assert.equal((await a.acquireOpenIDRefreshFlight(data('logout-before-refresh', 'late-worker'))).acquired, false);

    phase = 'failed_expired_and_isolated';
    assert.equal((await a.acquireOpenIDRefreshFlight(data('other-user', 'other-worker'))).acquired, true);
    assert.equal((await b.findOpenIDRefreshFlight({ key: 'other-user' })).status, 'pending');
    await a.failOpenIDRefreshFlight({ ...data('other-user', 'other-worker'), errorMessage: 'public fixture failure' });
    const retried = await b.acquireOpenIDRefreshFlight(data('other-user', 'retry-worker'));
    assert.equal(retried.acquired, true);
    assert.equal(retried.flight.errorMessage, undefined);
    await model.updateOne({ key: 'other-user' }, { $set: { expiresAt: later(-1000) } });
    assert.equal(await a.findOpenIDRefreshFlight({ key: 'other-user' }), null);
    assert.equal((await b.acquireOpenIDRefreshFlight(data('other-user', 'fresh-worker'))).acquired, true);
    assert.equal((await a.findOpenIDRefreshFlight({ key: 'same-session' })).status, 'revoked');
    // Caller-supplied opaque result is never logged on the exercised paths.
    assert.ok(!JSON.stringify(events).includes(ciphertext));
    phase = 'cleanup';
    return { scenario: 'J5-refresh-store-contract', passed: true, sourceRevision: revision,
      clients: 2, acquireWinners: 1, deliveryWinners: 1, logoutDeadlineSeconds: 5,
      keycloakRefresh: 'not_tested', tokenEncryption: 'not_tested', ttlExecution: 'not_tested' };
  } finally {
    try { if (model) await model.collection.drop(); }
    finally { await Promise.all(instances.map(instance => instance.disconnect())); }
  }
}

const started = performance.now();
const timer = setTimeout(() => {
  process.stderr.write(JSON.stringify({ scenario: 'J5-refresh-store-contract', passed: false, reason: 'deadline', phase }) + '\n');
  process.exit(1);
}, 120000);
try {
  if (process.argv.length !== 4 || process.argv[2] !== '--config') throw new Error('config required');
  const result = await exercise(JSON.parse(await privateFile(process.argv[3], 65536)));
  result.elapsedSeconds = Math.round(performance.now() - started) / 1000;
  result.deadlineSeconds = 120;
  assert.ok(result.elapsedSeconds < 120);
  process.stdout.write(JSON.stringify(result) + '\n');
} catch {
  process.stderr.write(JSON.stringify({ scenario: 'J5-refresh-store-contract', passed: false, phase }) + '\n');
  process.exitCode = 1;
} finally { clearTimeout(timer); }
