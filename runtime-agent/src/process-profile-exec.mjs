// Small build-probe adapter: the production ProcessSpec and supervisor own
// environment replacement, privilege dropping, deadline and process cleanup.
import { spawn } from 'node:child_process';
import { mkdir } from 'node:fs/promises';
import { resolve } from 'node:path';
import { pathToFileURL } from 'node:url';
import { buildProcessSpec, createProcessSpecTransfer, loadProcessProfile } from './process-spec.mjs';

// Allow the verifier's 180 s check window plus process setup and proof output.
export const SUPERVISOR_WATCHDOG_MS = 190_000;
// Marker lines name how the supervisor ended, with safe fields only. The
// build worker reads them (internal/tools/workspace_probe_diagnosis.go) and
// trusts them only with the nonce it passed in PANDBOX_WORKSPACE_PROBE_NONCE:
// the verifier runs as another user with a replaced environment.
export const WORKSPACE_PROBE_MARKER = 'PANDBOX_WORKSPACE_PROBE';
// The values a marker may name; the worker accepts the same lists.
const SIGNALS = new Set(['SIGABRT', 'SIGBUS', 'SIGFPE', 'SIGHUP', 'SIGILL', 'SIGINT', 'SIGKILL', 'SIGPIPE', 'SIGQUIT', 'SIGSEGV', 'SIGSYS', 'SIGTERM', 'SIGTRAP', 'SIGUSR1', 'SIGUSR2', 'SIGXCPU', 'SIGXFSZ']);
const SPAWN_ERRORS = new Set(['E2BIG', 'EACCES', 'EAGAIN', 'ECONNREFUSED', 'ECONNRESET', 'EMFILE', 'ENFILE', 'ENOENT', 'ENOEXEC', 'ENOMEM', 'EPERM', 'EPIPE', 'ETXTBSY']);

function errorCode(error) {
  return SPAWN_ERRORS.has(error?.code) ? error.code : 'unclassified';
}

// superviseWorkspaceProbe waits for the spec delivery and the supervisor and
// returns the adapter's exit code: the supervisor's, or 1 when a signal
// ended it.
export async function superviseWorkspaceProbe(child, delivered, {
  watchdogMs = SUPERVISOR_WATCHDOG_MS, report = line => console.error(line), now = Date.now,
  nonce = process.env.PANDBOX_WORKSPACE_PROBE_NONCE,
} = {}) {
  const began = now();
  const prefix = /^[0-9a-f]{32}$/.test(nonce ?? '') ? `${WORKSPACE_PROBE_MARKER} nonce=${nonce}` : WORKSPACE_PROBE_MARKER;
  const deadline = setTimeout(() => {
    report(`${prefix} deadline=supervisor_watchdog watchdog_ms=${watchdogMs}`);
    child.kill('SIGTERM');
  }, watchdogMs);
  try {
    const exited = new Promise((resolve, reject) => { child.once('error', reject); child.once('exit', (code, signal) => resolve({ code, signal })); });
    let result;
    try {
      // Both are handled from now on: a spawn error while the delivery is
      // pending ends the wait instead of becoming an unhandled rejection.
      [, result] = await Promise.all([delivered, exited]);
    } catch (error) {
      report(`${prefix} supervisor_error=${errorCode(error)} elapsed_ms=${now() - began}`);
      throw error;
    }
    const fields = [
      ...(result.code === null ? [] : [`supervisor_exit=${result.code}`]),
      ...(SIGNALS.has(result.signal) ? [`signal=${result.signal}`] : []),
      `elapsed_ms=${now() - began}`,
    ];
    report(`${prefix} ${fields.join(' ')}`);
    return result.code ?? 1;
  } finally { clearTimeout(deadline); }
}

if (process.argv[1] && import.meta.url === pathToFileURL(resolve(process.argv[1])).href) {
  const profile = await loadProcessProfile('/opt/pandbox/runtime/process-profile.json');
  const stateDir = '/var/lib/pandbox-runtime/workspace-verification';
  await mkdir(stateDir, { recursive: true, mode: 0o700 });
  const resourceID = 'workspace-verification';
  const spec = buildProcessSpec(profile, {
    mode: 'execution', resourceID, operationFingerprint: profile.digest,
    argv: ['/usr/local/bin/node', '/opt/pandbox/runtime/workspace-verify.mjs', ...process.argv.slice(2)], cwd: '/workspace/repo',
  });
  const transfer = await createProcessSpecTransfer(stateDir, spec);
  const child = spawn('/opt/pandbox/runtime/bin/pandbox-supervisor', [
    '--mode=execution', `--resource-id=${resourceID}`, `--state=${stateDir}/state.json`, `--spec-socket=${transfer.socketPath}`,
  ], { env: { PATH: '/usr/local/bin:/usr/bin:/bin', LANG: 'C.UTF-8' }, stdio: 'inherit' });
  try {
    process.exitCode = await superviseWorkspaceProbe(child, transfer.delivered);
  } finally { await transfer.cleanup(); }
}
