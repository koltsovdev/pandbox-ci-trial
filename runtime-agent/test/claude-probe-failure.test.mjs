import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import { mkdtemp, rm } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { fileURLToPath } from 'node:url';
import test from 'node:test';
import { PROBE_TIMEOUT_EXIT_CODE, ProbeTimeoutError } from '../src/claude-probe-timeout.mjs';
import { runClaudeProbe } from '../src/claude-probe-process.mjs';

const { claudeProbeFailure } = await import(process.env.PANDBOX_TEST_VERIFICATION_MODULE ?? '../../internal/tools/workspace_verify.mjs');
// The capability probe imports node-pty for its TUI step; the TUI step itself is
// not reached by the mismatch case below.
const ptyAvailable = await import('node-pty').then(() => true, () => false);
const cause = 'Claude artifact behavior could not be verified: TUI fixture did not complete within 10s';

test('probe timing failure is temporary and keeps the probe cause', () => {
  const failure = claudeProbeFailure({ message: '/usr/local/bin/node could not start or complete (exit 75)', exit: PROBE_TIMEOUT_EXIT_CODE, infrastructure: false, diagnostic: `warning\n${cause}\n` });
  assert.equal(failure.message, cause);
  assert.equal(failure.infrastructure, true);
  assert.equal(failure.reasonCode, 'workspace_claude_probe_timeout');
});

test('verifier timer kill is temporary even without a probe cause line', () => {
  const failure = claudeProbeFailure({ message: '/usr/local/bin/node could not start or complete (exit unknown)', exit: null, infrastructure: true, diagnostic: '' });
  assert.equal(failure.infrastructure, true);
  assert.match(failure.message, /time limit/);
});

test('behavior mismatch is an incompatibility with the probe cause', () => {
  const mismatch = 'Claude artifact behavior could not be verified: resume changed identity';
  const failure = claudeProbeFailure({ message: '/usr/local/bin/node could not start or complete (exit 1)', exit: 1, infrastructure: false, diagnostic: mismatch });
  assert.equal(failure.message, mismatch);
  assert.equal(failure.infrastructure, false);
  assert.equal(failure.reasonCode, 'workspace_claude_behavior_mismatch');
});

test('a failing CLI call is a mismatch, not a timeout', async () => {
  await assert.rejects(runClaudeProbe('/bin/false', '/tmp', { PATH: process.env.PATH }, ['--version']), (error) => !(error instanceof ProbeTimeoutError) && /CLI command failed: --version exit=1/.test(error.message));
});

test('capability probe reports a mismatch cause with exit 1', { skip: !ptyAvailable && 'node-pty is not installed' }, () => {
  const probe = fileURLToPath(new URL('../src/claude-capability-probe.mjs', import.meta.url));
  const result = spawnSync(process.execPath, [probe, '/bin/false'], { encoding: 'utf8', timeout: 20_000 });
  assert.equal(result.status, 1);
  assert.match(result.stderr, /^Claude artifact behavior could not be verified: CLI command failed: --version exit=1/m);
});

function fakeTerminal({ exitAfterMs, respond } = {}) {
  const terminal = { killed: false, data: [], exit: [] };
  terminal.onData = (listener) => terminal.data.push(listener);
  terminal.onExit = (listener) => terminal.exit.push(listener);
  terminal.write = (text) => {
    if (respond && text.includes('Pandbox fixture prompt')) respond(terminal);
  };
  terminal.kill = () => {
    terminal.killed = true;
    // A signaled process may still write its HOME before exit is observed.
    setTimeout(() => terminal.exit.forEach((listener) => listener({ exitCode: 0, signal: 9 })), 1);
  };
  // A process lives from its spawn: the exit timer starts there, not when the
  // fake is built (the probe's own setup before the spawn may take longer).
  terminal.spawn = () => {
    if (exitAfterMs !== undefined) setTimeout(() => terminal.exit.forEach((listener) => listener({ exitCode: 1, signal: 0 })), exitAfterMs);
    return terminal;
  };
  return terminal;
}

async function runTUI(terminal, requestCount = () => 0) {
  const { probeClaudeTUI } = await import('../src/claude-tui-probe.mjs');
  const home = await mkdtemp(join(tmpdir(), 'pandbox-tui-probe-'));
  try {
    return await probeClaudeTUI({ binary: 'claude', home, env: {}, provider: {}, settings: join(home, 'settings.json'), requestCount }, terminal.spawn);
  } finally {
    await rm(home, { recursive: true, force: true });
  }
}

// The fixed TUI window is timer logic over a fake terminal: drive it with the
// mock clock instead of waiting for it. One millisecond per event-loop turn
// rounds no production wait up to another interval. Times are taken from the
// probe itself (spawn and kill), not from the fixture's directory cleanup.
async function runTUIWithMockClock(t, terminal, requestCount = () => 0) {
  const { probeClaudeTUI } = await import('../src/claude-tui-probe.mjs');
  const home = await mkdtemp(join(tmpdir(), 'pandbox-tui-probe-'));
  t.after(() => rm(home, { recursive: true, force: true }));
  t.mock.timers.enable({ apis: ['setTimeout', 'Date'] });
  let spawnedAt, killedAt, outcome;
  const { spawn, kill } = terminal;
  terminal.spawn = () => { spawnedAt = Date.now(); return spawn(); };
  terminal.kill = (...args) => { killedAt = Date.now(); return kill(...args); };
  const probe = probeClaudeTUI({ binary: 'claude', home, env: {}, provider: {}, settings: join(home, 'settings.json'), requestCount }, terminal.spawn)
    .then(() => { outcome = {}; }, (error) => { outcome = { error }; });
  while (!outcome) {
    if (spawnedAt !== undefined) t.mock.timers.tick(1);
    await new Promise((resolve) => setImmediate(resolve));
  }
  await probe;
  const settledAt = Date.now();
  t.mock.timers.reset();
  return { ...outcome, spawnedAt, killedAt, settledAt };
}

test('a TUI that exits before the fixture completes is a mismatch with its own cause', { skip: !ptyAvailable && 'node-pty is not installed' }, async () => {
  const terminal = fakeTerminal({ exitAfterMs: 50 });
  const started = Date.now();
  await assert.rejects(runTUI(terminal), (error) => !(error instanceof ProbeTimeoutError) && /^TUI exited \(exit 1\) before completing the fixture$/.test(error.message));
  assert.ok(Date.now() - started < 2_000, 'an exited TUI must not wait for the time window');
  assert.equal(terminal.killed, false);
});

test('a TUI still running at the 10 s deadline stays a retryable timeout', { skip: !ptyAvailable && 'node-pty is not installed' }, async (t) => {
  const terminal = fakeTerminal();
  const { error, spawnedAt, killedAt, settledAt } = await runTUIWithMockClock(t, terminal);
  assert.ok(error instanceof ProbeTimeoutError && error.message === 'TUI fixture did not complete within 10s', String(error));
  // Still running until the fixed deadline, and timed out right at it.
  assert.ok(killedAt - spawnedAt >= 10_000, `the fixed TUI window was shortened: killed after ${killedAt - spawnedAt} ms`);
  assert.ok(settledAt - spawnedAt < 10_250, `the timeout came late: ${settledAt - spawnedAt} ms`);
  assert.equal(terminal.killed, true);
});

test('a successful TUI waits for exit before releasing HOME to the caller', { skip: !ptyAvailable && 'node-pty is not installed' }, async (t) => {
  let requests = 0;
  let exitedAt;
  const terminal = fakeTerminal({ respond: (t) => { requests++; t.data.forEach((listener) => listener('Pandbox fixture response')); } });
  terminal.onExit(() => { exitedAt = Date.now(); });
  const { error, killedAt, settledAt } = await runTUIWithMockClock(t, terminal, () => requests);
  assert.equal(error, undefined);
  assert.equal(requests, 1);
  assert.equal(terminal.killed, true);
  assert.ok(killedAt < exitedAt && exitedAt <= settledAt, 'caller can remove HOME before the terminal exits');
});
