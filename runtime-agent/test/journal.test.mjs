import test from 'node:test';
import assert from 'node:assert/strict';
import { appendFile, mkdtemp, readFile, rm, stat } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { Journal } from '../src/journal.mjs';

test('journal appends durably, compacts within a fixed budget and reports gaps', async t => {
  const directory = await mkdtemp(join(tmpdir(), 'pandbox-journal-'));
  t.after(() => rm(directory, { recursive: true, force: true }));
  const filename = join(directory, 'execution.jsonl');
  const limit = 32 * 1024;
  const journal = new Journal(filename, limit);
  for (let index = 0; index < 80; index++) await journal.append('stdout', Buffer.alloc(2048, index));
  assert.equal(journal.truncated, true);
  assert.ok(journal.bytes <= limit + 4096);
  assert.ok((await stat(filename)).size <= limit * 2 + 4096);
  const range = journal.range(1);
  assert.equal(range.gap, true);
  assert.equal(range.latest_cursor, 80);

  const restored = await Journal.open(filename, limit);
  assert.equal(restored.latest, journal.latest);
  assert.equal(restored.earliest, journal.earliest);
  assert.deepEqual(restored.range(restored.earliest - 1).chunks, journal.range(journal.earliest - 1).chunks);
});

test('journal recovery ignores only an incomplete final record', async t => {
  const directory = await mkdtemp(join(tmpdir(), 'pandbox-journal-torn-'));
  t.after(() => rm(directory, { recursive: true, force: true }));
  const filename = join(directory, 'execution.jsonl');
  const journal = new Journal(filename, 64 * 1024);
  await journal.append('stdout', Buffer.from('durable'));
  await appendFile(filename, '{"cursor":2');
  const restored = await Journal.open(filename, 64 * 1024);
  assert.equal(restored.latest, 1);
  assert.equal(Buffer.from(restored.range(0).chunks[0].data, 'base64').toString(), 'durable');
  assert.match(await readFile(filename, 'utf8'), /"cursor":2$/);
});

test('append waits behind compaction so fsynced output cannot be renamed away', async t => {
  const directory = await mkdtemp(join(tmpdir(), 'pandbox-journal-owner-'));
  t.after(() => rm(directory, { recursive: true, force: true }));
  const filename = join(directory, 'execution.jsonl');
  let releaseRename;
  let enteredRename;
  let blockOnce = true;
  const renameEntered = new Promise(resolve => { enteredRename = resolve; });
  const renameReleased = new Promise(resolve => { releaseRename = resolve; });
  const journal = new Journal(filename, 128, {
    beforeCompactRename: async () => {
      if (!blockOnce) return;
      blockOnce = false;
      enteredRename();
      await renameReleased;
    },
  });

  const compacting = journal.append('stdout', Buffer.from('a'.repeat(256)));
  await renameEntered;
  const following = journal.append('stdout', Buffer.from('must-survive'));
  releaseRename();
  await Promise.all([compacting, following]);
  await journal.onIdle();

  const restored = await Journal.open(filename, 128);
  const output = restored.range(0).chunks.map(chunk => Buffer.from(chunk.data, 'base64').toString()).join('');
  assert.match(output, /must-survive/);
});

test('zero cursor reports eviction while current readers keep full chunks', async t => {
  const directory = await mkdtemp(join(tmpdir(), 'pandbox-journal-continuous-'));
  t.after(() => rm(directory, { recursive: true, force: true }));
  const journal = new Journal(join(directory, 'output'), 4096);
  let after = 0;
  for (let index = 0; index < 12; index++) {
    const data = Buffer.alloc(2048, index);
    await journal.append('stdout', data);
    const range = journal.range(after, 512);
    assert.equal(range.gap, false);
    assert.deepEqual(Buffer.from(range.chunks[0].data, 'base64'), data);
    after = range.next_cursor;
    assert.ok(journal.bytes <= 4096);
  }
  assert.equal(journal.range(0).gap, true);
  assert.equal(journal.range(journal.earliest - 1).gap, false);
  assert.equal(journal.range(after).chunks.length, 0);
});

test('subscription item bounds do not truncate internal project snapshots', () => {
  const journal = new Journal('unused', 1 << 20);
  journal.chunks = Array.from({ length: 2050 }, (_, index) => ({ cursor: index + 1, stream: 'stdout', data: 'eA==', bytes: 52 }));
  journal.latest = 2050;
  assert.equal(journal.range(0, 512 * 1024, 2048).chunks.length, 2048);
  assert.equal(journal.range(0, 512 * 1024, 2048).has_more, true);
  assert.equal(journal.range(0).chunks.at(-1).cursor, 2050);
});
