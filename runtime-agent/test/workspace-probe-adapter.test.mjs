import assert from 'node:assert/strict';
import { EventEmitter } from 'node:events';
import test from 'node:test';
import { superviseWorkspaceProbe, SUPERVISOR_WATCHDOG_MS } from '../src/process-profile-exec.mjs';

// A supervisor child that exits as told, or when the adapter kills it.
function supervisor({ exit } = {}) {
  const child = new EventEmitter();
  child.killed = [];
  child.kill = signal => { child.killed.push(signal); setImmediate(() => child.emit('exit', null, signal)); };
  if (exit) setImmediate(() => child.emit('exit', ...exit));
  return child;
}

const NONCE = '0123456789abcdef0123456789abcdef';
const MARK = `PANDBOX_WORKSPACE_PROBE nonce=${NONCE}`;

function run(child, options = {}, delivered = Promise.resolve()) {
  const lines = [];
  let clock = 1_000;
  const now = () => (clock += 250);
  return { lines, result: superviseWorkspaceProbe(child, delivered, { report: line => lines.push(line), now, nonce: NONCE, ...options }) };
}

test('the watchdog allows the full workspace check window', async t => {
  t.mock.timers.enable({ apis: ['setTimeout'] });
  const child = supervisor();
  const { result } = run(child, { watchdogMs: SUPERVISOR_WATCHDOG_MS / 1000 });
  // Scale the 180 s check window to 180 ms. The old 100 s watchdog fires first.
  t.mock.timers.tick(180);
  assert.deepEqual(child.killed, []);
  child.emit('exit', 0, null);
  assert.equal(await result, 0);
});

test('a supervisor that exits reports its code and elapsed time and keeps the exit code', async () => {
  const child = supervisor({ exit: [3, null] });
  const { lines, result } = run(child);
  assert.equal(await result, 3);
  assert.deepEqual(lines, [`${MARK} supervisor_exit=3 elapsed_ms=250`]);
  assert.deepEqual(child.killed, []);
});

test('the watchdog names itself before it stops the supervisor', async () => {
  const child = supervisor();
  const { lines, result } = run(child, { watchdogMs: 5 });
  assert.equal(await result, 1);
  assert.deepEqual(child.killed, ['SIGTERM']);
  assert.deepEqual(lines, [
    `${MARK} deadline=supervisor_watchdog watchdog_ms=5`,
    `${MARK} signal=SIGTERM elapsed_ms=250`,
  ]);
});

test('a supervisor that cannot start reports only a safe error code', async () => {
  const child = supervisor();
  setImmediate(() => child.emit('error', Object.assign(new Error('spawn /opt/secret/path ENOENT'), { code: 'ENOENT' })));
  const { lines, result } = run(child);
  await assert.rejects(result, /ENOENT/);
  assert.deepEqual(lines, [`${MARK} supervisor_error=ENOENT elapsed_ms=250`]);
});

test('a failed spec transfer reports an unclassified error without its text', async () => {
  const child = supervisor();
  const { lines, result } = run(child, {}, Promise.reject(new Error('transfer failed: private detail')));
  await assert.rejects(result, /private detail/);
  assert.deepEqual(lines, [`${MARK} supervisor_error=unclassified elapsed_ms=250`]);
});

test('a spawn error while the spec delivery is pending is reported, not left unhandled', async () => {
  const unhandled = [];
  const onUnhandled = reason => unhandled.push(reason);
  process.on('unhandledRejection', onUnhandled);
  try {
    const child = supervisor();
    // The supervisor fails before it could take the spec: delivery never settles.
    setImmediate(() => child.emit('error', Object.assign(new Error('spawn failed'), { code: 'EACCES' })));
    const { lines, result } = run(child, {}, new Promise(() => {}));
    await assert.rejects(result, /spawn failed/);
    await new Promise(resolve => setImmediate(resolve));
    assert.deepEqual(unhandled, []);
    assert.deepEqual(lines, [`${MARK} supervisor_error=EACCES elapsed_ms=250`]);
  } finally { process.off('unhandledRejection', onUnhandled); }
});

test('codes and signals outside the lists are not named', async () => {
  const child = supervisor({ exit: [null, 'SIGPRIVATE'] });
  const { lines, result } = run(child);
  assert.equal(await result, 1);
  assert.deepEqual(lines, [`${MARK} elapsed_ms=250`]);

  const failing = supervisor();
  setImmediate(() => failing.emit('error', Object.assign(new Error('x'), { code: 'EPRIVATE_LOOKING_CODE' })));
  const spawn = run(failing);
  await assert.rejects(spawn.result);
  assert.deepEqual(spawn.lines, [`${MARK} supervisor_error=unclassified elapsed_ms=250`]);
});

test('without a valid nonce the markers carry none', async () => {
  const { lines, result } = run(supervisor({ exit: [0, null] }), { nonce: 'not-a-nonce' });
  assert.equal(await result, 0);
  assert.deepEqual(lines, ['PANDBOX_WORKSPACE_PROBE supervisor_exit=0 elapsed_ms=250']);
});
