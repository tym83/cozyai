import assert from 'node:assert/strict';
import { randomUUID } from 'node:crypto';
import { privateFile, connectionOptions } from './config.mjs';
import { verifyUpstream, revision } from './fetch-upstream.mjs';
let phase = 'configuration';

async function exercise(config) {
  const options = await connectionOptions(config);
  phase = 'schema_verification';
  await verifyUpstream();
  const { default: mongoose } = await import('mongoose');
  assert.equal(mongoose.version, '8.24.9');
  const { default: schema } = await import('./upstream/message.ts');
  const instance = new mongoose.Mongoose();
  const observer = new mongoose.Mongoose();
  const collections = [];
  const suffix = randomUUID().replaceAll('-', '');
  const message = (id, user = 'fixture-alice') => ({
    messageId: id, conversationId: 'fixture-conversation', user, tenantId: 'fixture-tenant',
    text: 'public workbench fixture', isCreatedByUser: true,
    content: [{ type: 'text', text: 'public workbench fixture' }],
  });
  try {
    phase = 'connect';
    await instance.connect(config.endpoint, options);
    phase = 'indexes';
    const models = ['a', 'b'].map(side => instance.model(`Fixture_${side}`, schema.clone(), `wb_${suffix}_${side}`));
    for (const model of models) {
      await model.createCollection();
      collections.push(model.collection);
      await model.createIndexes();
      const indexes = await model.listIndexes();
      for (const [key, settings] of schema.indexes()) {
        const actual = indexes.find(index => JSON.stringify(index.key) === JSON.stringify(key));
        assert.ok(actual);
        for (const option of ['unique', 'expireAfterSeconds', 'partialFilterExpression']) {
          if (settings[option] !== undefined) assert.deepEqual(actual[option], settings[option]);
        }
      }
      assert.ok(indexes.some(index => index.unique && index.key.messageId === 1 && index.key.user === 1 && index.key.tenantId === 1));
      assert.ok(indexes.some(index => index.key.expiredAt === 1 && index.expireAfterSeconds === 0));
    }
    const [first, second] = models;
    await first.create(message('baseline'));
    await observer.connect(config.endpoint, options);
    const observed = observer.connection.db.collection(first.collection.name);
    assert.equal(await observed.countDocuments({ messageId: 'baseline' }), 1);
    const session = await instance.startSession();
    try {
      phase = 'commit';
      session.startTransaction();
      await first.create([message('committed')], { session });
      await second.create([message('committed')], { session });
      assert.equal(await observed.countDocuments({ messageId: 'committed' }), 0);
      await session.commitTransaction();
      assert.equal(await observed.countDocuments({ messageId: 'committed' }), 1);
      assert.equal(await first.countDocuments({}), 2);
      assert.equal(await second.countDocuments({}), 1);

      phase = 'abort';
      session.startTransaction();
      await first.create([message('aborted')], { session });
      await second.create([message('aborted')], { session });
      assert.equal(await observed.countDocuments({ messageId: 'aborted' }), 0);
      await session.abortTransaction();
      assert.equal(await first.countDocuments({ messageId: 'aborted' }), 0);
      assert.equal(await second.countDocuments({ messageId: 'aborted' }), 0);

      // A duplicate in the second collection must roll back the first write too.
      phase = 'duplicate_abort';
      session.startTransaction();
      await first.create([message('partial-write')], { session });
      await assert.rejects(second.create([message('committed')], { session }), error => error.code === 11000);
      await session.abortTransaction();
      assert.equal(await first.countDocuments({ messageId: 'partial-write' }), 0);
    } finally { await session.endSession(); }

    phase = 'queries';
    await first.create(message('foreign', 'fixture-bob'));
    const owned = { conversationId: 'fixture-conversation', user: 'fixture-alice', tenantId: 'fixture-tenant' };
    assert.equal(await first.countDocuments(owned), 2);
    const page = await first.find(owned).sort({ createdAt: 1, _id: 1 }).limit(1).lean();
    assert.equal(page.length, 1);
    assert.equal(page[0].user, 'fixture-alice');
    assert.ok(page[0].createdAt instanceof Date);
    assert.equal(page[0].content[0].text, 'public workbench fixture');
    const changed = await first.findOneAndUpdate({ ...owned, messageId: 'baseline' },
      { $inc: { tokenCount: 1 }, $set: { unfinished: true } }, { new: true }).lean();
    assert.equal(changed.tokenCount, 1);
    const bulk = await first.bulkWrite([{ updateOne: { filter: { ...owned, messageId: 'baseline' }, update: { $set: { unfinished: false } } } }]);
    assert.equal(bulk.modifiedCount, 1);
    const groups = await first.aggregate([{ $match: owned }, { $group: { _id: '$user', total: { $sum: 1 } } }]);
    assert.deepEqual(groups, [{ _id: 'fixture-alice', total: 2 }]);
    assert.equal(await second.countDocuments({}), 1);
    phase = 'cleanup';
    return { scenario: 'J5-document-store-contract', passed: true, schemaRevision: revision,
      mongoose: mongoose.version, collections: 2, commitChecks: 2, abortChecks: 3,
      separateClientVisibilityChecks: 3,
      applicationHistoryAndACL: 'not_tested', ttlExecution: 'not_tested' };
  } finally {
    try {
      for (const collection of collections) await collection.drop();
    } finally { await Promise.all([instance.disconnect(), observer.disconnect()]); }
  }
}

const started = performance.now();
const timer = setTimeout(() => {
  process.stderr.write(JSON.stringify({ scenario: 'J5-document-store-contract', passed: false, reason: 'deadline', phase }) + '\n');
  process.exit(1);
}, 120000);
try {
  if (process.argv.length !== 4 || process.argv[2] !== '--config') throw new Error('config required');
  const config = JSON.parse(await privateFile(process.argv[3], 65536));
  const result = await exercise(config);
  result.elapsedSeconds = Math.round(performance.now() - started) / 1000;
  result.deadlineSeconds = 120;
  assert.ok(result.elapsedSeconds < 120);
  process.stdout.write(JSON.stringify(result) + '\n');
} catch {
  process.stderr.write(JSON.stringify({ scenario: 'J5-document-store-contract', passed: false, phase }) + '\n');
  process.exitCode = 1;
} finally { clearTimeout(timer); }
