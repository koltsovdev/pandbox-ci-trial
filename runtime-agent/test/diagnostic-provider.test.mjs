import assert from 'node:assert/strict';
import fs from 'node:fs/promises';
import os from 'node:os';
import path from 'node:path';
import test from 'node:test';
import { createDiagnosticProvider } from '../src/diagnostic-provider.mjs';

test('terminal trace retirement waits for the durable resolution audit acknowledgement', async () => {
  const root = await fs.mkdtemp(path.join(os.tmpdir(), 'provider-retirement-'));
  let attempts = 0, cleanups = 0;
  const audits = [];
  const resolved = [];
  const provider = createDiagnosticProvider({
    now: () => 0, progressClocks: new Map(), cleanupTrace: async root => { cleanups++; await fs.rmdir(root); }, resolved: id => resolved.push(id),
    recordAudit: async name => { audits.push(name); if (name === 'diagnostic_incident_resolved' && ++attempts === 1) throw new Error('audit unavailable'); },
  });
  const execution = { id: 'execution', status: 'succeeded', provider_trace_root: root, diagnostic_observation: { diagnostic_id: 'diagnostic' } };
  try {
    await assert.rejects(provider.pollTrace(execution), /audit unavailable/);
    assert.equal(execution.diagnostic_observation.trace_finalized, undefined);
    assert.deepEqual(resolved, []);
    await assert.rejects(fs.stat(root), { code: 'ENOENT' });
    await provider.pollTrace(execution);
    assert.equal(attempts, 2);
    assert.equal(execution.diagnostic_observation.trace_finalized, true);
    assert.deepEqual(resolved, ['execution']);
    await provider.pollTrace(execution);
    assert.equal(cleanups, 1);
    assert.equal(attempts, 2);
    assert.deepEqual(audits, ['diagnostic_incident_resolved', 'diagnostic_incident_resolved']);
  } finally { await fs.rm(root, { recursive: true, force: true }); }
});
