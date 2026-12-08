import { failureDiagnostic } from './failure-diagnostics.mjs';
export function observeProbeProcess(child, { timeoutMS = 40_000, outputLimit = Infinity, kill = () => child.kill('SIGKILL') } = {}) {
  const stdout = [];
  const stderr = [];
  const collect = (chunks, value) => {
    chunks.push(value);
    if (Number.isFinite(outputLimit)) {
      const bounded = Buffer.concat(chunks).subarray(-outputLimit);
      chunks.splice(0, chunks.length, bounded);
    }
  };
  child.stdout?.on('data', value => collect(stdout, value));
  child.stderr?.on('data', value => collect(stderr, value));
  return new Promise(resolve => {
    let settled = false;
    let timedOut = false;
    let launchFailed = false;
    let timer;
    const finish = result => {
      if (settled) return;
      settled = true;
      clearTimeout(timer);
      resolve({ ...result, timedOut, stdout: Buffer.concat(stdout), stderr: Buffer.concat(stderr) });
    };
    child.once('error', async error => { launchFailed=true; finish({ exitCode: null, signal: null, launchError: typeof error.code==='string' && /^[A-Z0-9_]{1,64}$/.test(error.code)?error.code:'launch_failed', failure: await failureDiagnostic(error,{stage:'spawn',path:child.spawnfile}) }); });
    child.once('close', (exitCode, signal) => { if(!launchFailed) finish({ exitCode, signal, launchError: '' }); });
    timer = setTimeout(() => { timedOut = true; try { kill(); } catch { child.kill('SIGKILL'); } }, timeoutMS);
  });
}

// A required Codex contract is unsupported only when the real client proves a
// contradictory behavior. Harness exits, deadlines and missing observations
// are infrastructure uncertainty and must remain retryable.
export function classifyConsumerProbe({ timedOut = false, launchError = '', exitCode, signal = null, observed = [], consumerRefreshes = 0, output = '', projectionPreserved = true }) {
  if (timedOut || launchError) return { result: 'probe_error', reason: timedOut ? 'deadline_exceeded' : 'launch_failed' };
	if (signal) return { result: 'probe_error', reason: 'terminated_by_signal' };

  const rotated = observed[0] === 0 && observed.at(-1) === 1 && observed.every(value => value === 0 || value === 1);
  const markerObserved = output.includes('projection-ok') || output.includes('projection_ok');
  if (exitCode === 0 && rotated && consumerRefreshes === 0 && markerObserved && projectionPreserved) return { result: 'compatible' };

  if (consumerRefreshes > 0) return { result: 'incompatible', reason: 'consumer_attempted_refresh' };
  if (!projectionPreserved) return { result: 'incompatible', reason: 'consumer_replaced_projection' };
  if (exitCode === 0 && observed.includes(0) && !observed.includes(1)) return { result: 'incompatible', reason: 'credential_rotation_not_observed' };
  return { result: 'probe_error', reason: 'behavior_unconfirmed' };
}

// Concurrent expired requests share the same publication, including its failure.
// A second writer must not rename the first writer's temporary projection.
export function createProbeRotation(publish) {
  let publication;
  return () => publication ??= Promise.resolve().then(publish);
}
