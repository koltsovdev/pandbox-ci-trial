import assert from 'node:assert/strict';
import { spawn } from 'node:child_process';
import { existsSync } from 'node:fs';
import { access, mkdtemp, readdir, rm } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import test from 'node:test';
import { removeProbeHome } from '../src/claude-probe-cleanup.mjs';
const { probeHomeCleanup } = await import(process.env.PANDBOX_TEST_VERIFICATION_MODULE ?? '../../internal/tools/workspace_verify.mjs');

// Stands in for the probe's observer hook after Claude gave up on it: its own
// session, HOME and working directory in the probe HOME, still writing there.
function lateHook(home) {
  const script = `const { writeFileSync } = require('node:fs');
for (let i = 0; ; i++) try { writeFileSync(${JSON.stringify(home)} + '/events-' + (i % 64), 'x'); } catch {}`;
  return spawn(process.execPath, ['-e', script], { cwd: home, env: { HOME: home, PATH: process.env.PATH }, detached: true, stdio: 'ignore' });
}

function within(promise, ms, message) {
  let timer;
  const deadline = new Promise((_, reject) => { timer = setTimeout(() => reject(new Error(message)), ms); });
  return Promise.race([promise, deadline]).finally(() => clearTimeout(timer));
}

async function firstWrite(home, exited) {
  let gone = false;
  exited.then(() => { gone = true; });
  while ((await readdir(home)).length === 0) {
    if (gone) throw new Error('the stand-in hook exited before writing into HOME');
    await new Promise((resolve) => setTimeout(resolve, 10));
  }
}

test('the probe HOME is removed after the hook still writing into it is stopped', { skip: !existsSync('/proc/self/environ') && 'needs /proc', timeout: 30_000 }, async (t) => {
  const home = await mkdtemp(join(tmpdir(), 'pandbox-claude-capability-'));
  const hook = lateHook(home);
  const exited = new Promise((resolve) => hook.once('exit', (code, signal) => resolve(signal ?? code)));
  t.after(async () => {
    try { process.kill(-hook.pid, 'SIGKILL'); } catch {}
    await rm(home, { recursive: true, force: true });
  });
  // Node can take seconds to start on a loaded runner: wait for the first
  // write, then hold the stop itself to a deadline.
  await within(firstWrite(home, exited), 15_000, 'the stand-in hook did not start writing into HOME within 15 s');
  const cleanup = await removeProbeHome(home);
  assert.equal(await within(exited, 2_000, 'the late hook is still running 2 s after cleanup'), 'SIGKILL');
  assert.equal(cleanup.status, 'removed');
  assert.ok(cleanup.stopped_processes >= 1);
  await assert.rejects(access(home), { code: 'ENOENT' });
});

test('a HOME that still cannot be removed is reported as failed, once and without retries', async (t) => {
  const home = await mkdtemp(join(tmpdir(), 'pandbox-claude-capability-'));
  t.after(() => rm(home, { recursive: true, force: true }));
  const calls = [];
  const failing = async (_, options) => {
    calls.push(options);
    throw Object.assign(new Error('directory not empty'), { code: 'ENOTEMPTY' });
  };
  assert.deepEqual(await removeProbeHome(home, failing), { status: 'failed', code: 'ENOTEMPTY', stopped_processes: 0 });
  assert.deepEqual(calls, [{ recursive: true, force: true }]);
});

test('only an errno code leaves the probe, never a path or message', async (t) => {
  const home = await mkdtemp(join(tmpdir(), 'pandbox-claude-capability-'));
  t.after(() => rm(home, { recursive: true, force: true }));
  const failing = async () => { throw new Error(`cannot remove ${home}`); };
  assert.deepEqual(await removeProbeHome(home, failing), { status: 'failed', code: 'unknown', stopped_processes: 0 });
});

test('the cleanup outcome reaches the installed:claude evidence as metadata', () => {
  assert.deepEqual(probeHomeCleanup({ status: 'failed', code: 'ENOTEMPTY', stopped_processes: 2 }),
    { probe_home_cleanup: 'failed', probe_home_stopped_processes: 2, probe_home_cleanup_code: 'ENOTEMPTY' });
  assert.deepEqual(probeHomeCleanup({ status: 'removed', stopped_processes: 1 }),
    { probe_home_cleanup: 'removed', probe_home_stopped_processes: 1 });
  assert.deepEqual(probeHomeCleanup({ status: 'failed', code: '/tmp/x: busy', stopped_processes: -1 }),
    { probe_home_cleanup: 'failed', probe_home_stopped_processes: 0, probe_home_cleanup_code: 'unknown' });
  // A probe from before this report leaves the evidence as it was.
  assert.deepEqual(probeHomeCleanup(undefined), {});
});
