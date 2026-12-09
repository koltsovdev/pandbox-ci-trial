import test from 'node:test';
import assert from 'node:assert/strict';
import { mkdtemp, readdir, rm } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { atomicJSON, readJSON } from '../src/durable-store.mjs';

test('atomic JSON commits concurrent revisions without corrupt or stray temporary files', async t => {
  const directory = await mkdtemp(join(tmpdir(), 'pandbox-durable-store-'));
  t.after(() => rm(directory, { recursive: true, force: true }));
  const filename = join(directory, 'nested', 'record.json');
  await Promise.all(Array.from({ length: 16 }, (_, revision) => atomicJSON(filename, { revision, value: 'x'.repeat(1024) })));
  const record = await readJSON(filename);
  assert.equal(typeof record.revision, 'number');
  assert.equal(record.value.length, 1024);
  assert.deepEqual((await readdir(join(directory, 'nested'))).filter(name => name.endsWith('.tmp')), []);
});
