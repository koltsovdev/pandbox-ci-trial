import test from 'node:test';
import assert from 'node:assert/strict';
import { spawn } from 'node:child_process';
import { classifyConsumerProbe, observeProbeProcess, createProbeRotation } from './codex_auth_probe_result.mjs';

test('Codex capability classification requires evidence before permanent rejection', () => {
  assert.deepEqual(classifyConsumerProbe({ exitCode: 0, observed: [0, 1], output: 'projection-ok' }), { result: 'compatible' });
  assert.deepEqual(classifyConsumerProbe({ exitCode: 1, observed: [0], output: '' }), { result: 'probe_error', reason: 'behavior_unconfirmed' });
  assert.deepEqual(classifyConsumerProbe({ timedOut: true }), { result: 'probe_error', reason: 'deadline_exceeded' });
  assert.deepEqual(classifyConsumerProbe({ exitCode: null, signal: 'SIGTERM' }), { result: 'probe_error', reason: 'terminated_by_signal' });
  assert.deepEqual(classifyConsumerProbe({ exitCode: null, signal: 'SIGKILL' }), { result: 'probe_error', reason: 'terminated_by_signal' });
  assert.deepEqual(classifyConsumerProbe({ exitCode: 1, observed: [0], consumerRefreshes: 1 }), { result: 'incompatible', reason: 'consumer_attempted_refresh' });
  assert.deepEqual(classifyConsumerProbe({ exitCode: 0, observed: [0] }), { result: 'incompatible', reason: 'credential_rotation_not_observed' });
  assert.deepEqual(classifyConsumerProbe({ exitCode: 0, observed: [0, 1], output: 'projection-ok', projectionPreserved: false }), { result: 'incompatible', reason: 'consumer_replaced_projection' });
});

test('probe process observation classifies launch, signal, and deadline without null dereference', async () => {
  const missing = await observeProbeProcess(spawn('/definitely/missing/pandbox-probe', [], { stdio: ['ignore', 'pipe', 'pipe'] }), { timeoutMS: 100 });
  assert.match(missing.launchError, /ENOENT/);
  assert.equal(missing.exitCode, null);

  const signaledChild = spawn(process.execPath, ['-e', `process.kill(process.pid, 'SIGTERM')`], { stdio: ['ignore', 'pipe', 'pipe'] });
  const signaled = await observeProbeProcess(signaledChild, { timeoutMS: 1000 });
  assert.equal(signaled.signal, 'SIGTERM');
  assert.deepEqual(classifyConsumerProbe(signaled), { result: 'probe_error', reason: 'terminated_by_signal' });

  const hangingChild = spawn(process.execPath, ['-e', `setInterval(()=>{},1000)`], { stdio: ['ignore', 'pipe', 'pipe'] });
  const deadline = await observeProbeProcess(hangingChild, { timeoutMS: 30 });
  assert.equal(deadline.timedOut, true);
  assert.deepEqual(classifyConsumerProbe(deadline), { result: 'probe_error', reason: 'deadline_exceeded' });
});

test('concurrent expired requests await one projection publication and preserve failures', async () => {
  let release;
  const barrier = new Promise(resolve => { release = resolve; });
  let publications = 0;
  let completed = 0;
  const rotate = createProbeRotation(async () => { publications++; await barrier; });
  const requests = Array.from({ length: 32 }, () => rotate().then(() => completed++));
  await new Promise(resolve => setImmediate(resolve));
  assert.equal(publications, 1);
  assert.equal(completed, 0);
  release();
  await Promise.all(requests);
  await rotate();
  assert.equal(publications, 1);
  assert.equal(completed, 32);

  const failure = new Error('publication failed');
  let attempts = 0;
  const failedRotation = createProbeRotation(async () => { attempts++; throw failure; });
  const outcomes = await Promise.allSettled(Array.from({ length: 32 }, failedRotation));
  assert.equal(attempts, 1);
  for (const outcome of outcomes) {
    assert.equal(outcome.status, 'rejected');
    assert.equal(outcome.reason, failure);
  }
  await assert.rejects(failedRotation(), error => error === failure);
  assert.equal(attempts, 1);
});
