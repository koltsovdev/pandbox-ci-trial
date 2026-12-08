import test from 'node:test';
import assert from 'node:assert/strict';
import { mkdtemp, rm, readdir } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { ExecutionJournalStore, JOURNAL_CHARGE, SEGMENT_CHARGE } from '../src/execution-journal.mjs';
import { atomicJSON, readJSON } from '../src/durable-store.mjs';

async function fixture(t) {
 const directory = await mkdtemp(join(tmpdir(), 'pandbox-output-lifetime-'));
 t.after(() => rm(directory, { recursive: true, force: true }));
 const history = join(directory, 'history');
 const checkpoint = id => latest => atomicJSON(join(directory, `${id}.json`), { latest, status: 'succeeded', operation_id: id });
 const hooks = { readCheckpoint: async id => (await readJSON(join(directory, `${id}.json`)).catch(error => error.code === 'ENOENT' ? null : Promise.reject(error)))?.latest ?? null };
 const open = () => ExecutionJournalStore.open(history, { limit: 4 << 20, hooks });
 return { directory, history, checkpoint, hooks, open, store: await open() };
}

test('completed tiny executions recycle output metadata without losing final gap checkpoints', async t => {
 const { store, open, checkpoint, hooks, history } = await fixture(t);
 const first = await store.create('completed-0');
 await first.append('stdout', Buffer.from('x'));
 await store.seal(first.id, checkpoint(first.id));
 for (let i = 1; i < 600; i++) {
  const journal = await store.create(`completed-${i}`);
  await journal.append('stdout', Buffer.from('x'));
  await store.seal(journal.id, checkpoint(journal.id));
  assert.ok(store.bytes <= store.limit);
 }
 assert.equal(store.failure, undefined);
 assert.ok(store.journals.size < 20, 'resident output indexes depend on retained space, not lifetime executions');
 assert.equal(store.minimum(), 0);
 assert.equal((await readdir(history)).length, store.journals.size);
 const page = await first.range(0);
 assert.deepEqual({ earliest: page.earliest_cursor, latest: page.latest_cursor, gap: page.gap, next: page.next_cursor, more: page.has_more, chunks: page.chunks }, { earliest: 2, latest: 1, gap: true, next: 1, more: false, chunks: [] });
 assert.equal(await hooks.readCheckpoint(first.id), 1);
 const recovered = await open();
 assert.equal(recovered.bytes, store.bytes);
 await assert.rejects(recovered.create(first.id), /execution_output_completed/);
 assert.equal(Buffer.from((await recovered.journals.get('completed-599').range()).chunks[0].data, 'base64').toString(), 'x');
});

for (const boundary of ['afterCheckpoint', 'afterRetireRename']) {
 test(`retired cursor recovery survives lost acknowledgement at ${boundary}`, async t => {
  const { store, open, checkpoint, hooks, history } = await fixture(t);
  const journal = await store.create('accepted');
  await journal.append('stdout', Buffer.from('committed'));
  await store.seal(journal.id, checkpoint(journal.id));
  hooks[boundary] = () => { throw Object.assign(new Error('lost acknowledgement'), { code: 'EIO' }); };
  const allocation = { allocated_bytes: 0, reclaim_execution_id: journal.id, reclaim_cursor: 1 };
  await assert.rejects(store.allocate(allocation, false, async () => {}));
  assert.equal(await hooks.readCheckpoint(journal.id), 1);
  assert.ok(store.bytes >= JOURNAL_CHARGE, 'uncertain removal remains charged');
  delete hooks[boundary];
  const recovered = await open();
  await recovered.seal(journal.id, checkpoint(journal.id));
  await recovered.allocate(allocation, true, async () => {});
  assert.equal(recovered.bytes, 0);
  assert.deepEqual(await readdir(history), []);
  await assert.rejects(recovered.create(journal.id), /execution_output_completed/);
 });
}

test('allocation pressure can recover after growth without poisoning storage', async t => {
 const { store } = await fixture(t);
 const journal = await store.create('active');
 await store.setLimit(JOURNAL_CHARGE);
 await assert.rejects(journal.append('stdout', Buffer.from('retry after grant')), error => error.code === 'output_allocation_exhausted');
 assert.equal(store.failure, undefined);
 await store.setLimit(JOURNAL_CHARGE + SEGMENT_CHARGE);
 assert.equal((await journal.append('stdout', Buffer.from('retry after grant')))[0].cursor, 1);
 assert.equal(Buffer.from((await journal.range()).chunks[0].data, 'base64').toString(), 'retry after grant');
});
