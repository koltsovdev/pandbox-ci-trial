import {fileURLToPath} from 'node:url';
import { spawn } from 'node:child_process';
import { writeFile } from 'node:fs/promises';
import { sanitizeFailure } from './failure-diagnostics.mjs';
import { observeProbeProcess } from './codex_auth_probe_result.mjs';

const roles = new Set(['managed_exec', 'plain_tui', 'app_server', 'auth_owner', 'observer']);
export function normalizeCapability(role, processResult) {
  if (!roles.has(role)) throw new Error('unknown capability role');
  const failure = reason_code => ({ status: 'probe_error', reason_code });
  if (processResult.timedOut) return failure('deadline_exceeded');
  if (processResult.launchError) return failure('launch_failed');
  if (processResult.signal) return failure('terminated_by_signal');
  const text = processResult.stdout.toString().trim();
  if (!text) return failure('empty_output');
  let raw;
  try { raw = JSON.parse(text.split('\n').at(-1)); } catch { return failure('invalid_output'); }
  if (!raw || typeof raw !== 'object') return failure('invalid_output');
  const status = role === 'observer' ? raw.status : ({ compatible: 'verified', incompatible: 'unsupported', probe_error: 'probe_error' })[raw.result];
  const reason = role === 'observer' ? raw.reason_code : raw.reason;
  if (!['verified', 'unsupported', 'probe_error'].includes(status)) return failure('invalid_output');
  // Consumer incompatibility deliberately exits 3; observer incompatibility
  // exits 0. A signal/deadline/noncontract exit can never establish behavior.
  if (processResult.exitCode !== 0 && !(status === 'unsupported' && role !== 'observer' && processResult.exitCode === 3) && !(status === 'probe_error' && processResult.exitCode === 2)) return failure('process_failed');
  if (status !== 'verified') return /^[a-z][a-z0-9_]{0,95}$/.test(reason ?? '') ? { status, reason_code: reason } : failure('invalid_reason');
  if (role === 'observer') {
    if (raw.adapter_contract !== 'codex-app-server-v1' || raw.metadata_provider !== 'proxy-v1') return failure('invalid_observer_contract');
    return { status, adapter_contract: raw.adapter_contract, metadata_provider: raw.metadata_provider };
  }
  return { status };
}

// Never publish arbitrary stderr: probes may include auth files or client
// output. Preserve known launch/import/filesystem fault codes, not their data.
function stderrEvidence(bytes) {
  const text = bytes.toString();
  return [...new Set(text.match(/\b(?:ERR_MODULE_NOT_FOUND|ERR_DLOPEN_FAILED|ERR_REQUIRE_ESM|MODULE_NOT_FOUND|EACCES|EPERM|ENOENT|ENOMEM|ENOSPC|SyntaxError|TypeError|ReferenceError)\b/g) ?? [])].slice(0, 12);
}

export async function runCapabilityProbe(role, command, { stage, identity, timeoutMS = 50_000 } = {}) {
  const started = Date.now();
  const child = spawn(command[0], command.slice(1), { env: {...process.env,PANDBOX_DIAGNOSTIC_ROLE:role,NODE_OPTIONS:`--import=${fileURLToPath(new URL('./probe-failure-loader.mjs',import.meta.url))}`}, detached: true, stdio: ['ignore', 'pipe', 'pipe'] });
  const processResult = await observeProbeProcess(child, { timeoutMS, outputLimit: 16_384, kill: () => { try { process.kill(-child.pid, 'SIGKILL'); } catch { child.kill('SIGKILL'); } } });
  // A probe can leave helpers after its direct child exits. It owns this group.
  if (child.pid) { try { process.kill(-child.pid, 'SIGKILL'); } catch { /* already stopped */ } }
  let envelope; try { envelope=JSON.parse(processResult.stdout.toString().trim().split('\n').at(-1))?.diagnostic; } catch {}
  return { ...normalizeCapability(role, processResult), diagnostic: {
    failure: sanitizeFailure(processResult.failure ?? envelope), role, stage, identity, launched: Boolean(child.pid), exit_code: processResult.exitCode,
    signal: processResult.signal, timeout: processResult.timedOut,
    elapsed_ms: Date.now() - started, platform: `${process.platform}/${process.arch}`,
    stderr_codes: stderrEvidence(processResult.stderr),
    stderr_modules: ['@xterm/headless', 'node-pty', 'ws'].filter(name => processResult.stderr.toString().includes(name)),
    runner_uid: process.getuid?.(),
    requested_uid: command.includes('--reuid=1000') ? 1000 : process.getuid?.(),
  } };
}

// Both Dockerfile and archive-based reprobe enter this same runner.
if (process.argv[1]?.endsWith('/codex_capability_probe_runner.mjs')) {
  const [stage, identity, role, format, target, ...command] = process.argv.slice(2);
  if (!roles.has(role) || !['--file', '--marker'].includes(format) || !command.length) throw new Error('invalid capability runner invocation');
  const result = await runCapabilityProbe(role, command, { stage, identity });
  const payload = JSON.stringify(result) + '\n';
  if (format === '--file') await writeFile(target, payload, { mode: 0o644 });
  else process.stdout.write(target + payload);
}
