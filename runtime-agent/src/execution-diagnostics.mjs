import { readFile, rm } from 'node:fs/promises';
import { resourceSnapshot } from './resource-diagnostics.mjs';
import { createDiagnosticIncidents } from './diagnostic-incidents.mjs';
import { createDiagnosticProvider } from './diagnostic-provider.mjs';
import { createDiagnosticSampling } from './diagnostic-sampling.mjs';
import { observeClaudeRow, observeCodexAppServerRow, toolPending } from './execution-boundaries.mjs';

// liveRows parses the complete JSON lines of one stream; an unfinished line
// waits for its next chunk, and a runaway line is dropped (boundary rows are
// short). Lines that cannot be JSON objects are not parsed.
const LIVE_LINE_LIMIT = 4 << 20;
function liveRows(state, key, data) {
  const lines = (state[key] + (data ? Buffer.from(data).toString('utf8') : '')).split('\n');
  state[key] = lines.pop();
  if (state[key].length > LIVE_LINE_LIMIT) state[key] = '';
  return lines.map(line => { if (!line.startsWith('{')) return null; try { return JSON.parse(line); } catch { return null; } });
}

const finished = execution => ['succeeded', 'failed', 'canceled', 'lost'].includes(execution.status);

const observationOf = execution => execution.diagnostic_observation ??= {
  observation_state: 'progress_unavailable', pending_boundary: 'provider_boundary_unobservable',
  last_progress_at: execution.started_at ?? execution.created_at,
};

// One observer, separate from output queues. Lifecycle owners and the trusted
// supervisor alone decide process status, deadlines and cancellation.
export function startExecutionDiagnostics({ executions, recordAudit: appendAudit, stateDir,
  now = () => performance.timeOrigin + performance.now(), tickMillis = 1000,
  staleMillis = 300000, role = 'workspace', snapshot = resourceSnapshot,
  collectionFailed = () => {},
  cleanupTrace = root => rm(root, { recursive: true, force: true }),
  activeResources = () => false,
  readDenials = async () => {
    const text = await readFile('/sys/fs/cgroup/workloads/pids.events', { encoding: 'utf8', signal: AbortSignal.timeout(500) });
    return Number(text.match(/^max (\d+)$/m)?.[1]);
  },
}) {
  // The production audit owner resolves null when queueing or persistence fails.
  // Awaiting that result alone is not acknowledgment of durable evidence.
  const recordAudit = async (action, fields) => {
    const receipt = await appendAudit(action, fields);
    if (receipt == null) throw Object.assign(new Error('Diagnostic audit was not durably acknowledged'), {
      code: 'diagnostic_audit_unconfirmed',
    });
    return receipt;
  };
  const progressClocks = new Map();
  // A live (pair) process emits no provider trace. Its stdin and output are its
  // progress. It is stalled while input it was given has no output after it,
  // or while a turn it started has not completed: output inside a turn only
  // renews the clock. A process waiting for its next message is idle.
  // While a tool it started is pending, the agent is running a command: the
  // pending operation and its start time are the evidence, not a stall.
  const liveStates = new Map();
  const stalled = execution => {
    if (toolPending(execution)) return false;
    if (!execution.live_input) return true;
    const state = liveStates.get(execution.id);
    return Boolean(state && (state.awaiting || state.turn));
  };
  let busy = false, closing = false;
  const sampling = createDiagnosticSampling({ now, readDenials, snapshot, role, recordAudit });
  const incidents = createDiagnosticIncidents({ recordAudit, stateDir, snapshot, role, now, intensify: sampling.intensify });
  const provider = createDiagnosticProvider({ recordAudit, now, progressClocks, cleanupTrace, resolved: incidents.forget });

  async function tick() {
    if (busy && !closing) sampling.skippedTick();
    if (busy || closing) return;
    busy = true;
    const tickStartedAt = now();
    try {
      await incidents.drain();
      for (const execution of executions.values()) {
        const observation = observationOf(execution);
        if (!progressClocks.has(execution.id)) progressClocks.set(execution.id, now() - Math.max(0, now() - (Date.parse(observation.last_progress_at) || now())));
        await provider.pollTrace(execution);
        if (!finished(execution) && execution.status !== 'canceling' && stalled(execution) && now() - progressClocks.get(execution.id) > staleMillis) {
          observation.observation_state = 'no_recent_progress'; await incidents.incident(execution, 'no_recent_progress');
        }
        if (execution.status === 'canceling') await incidents.incident(execution, 'stop_requested');
        if (finished(execution)) { progressClocks.delete(execution.id); liveStates.delete(execution.id); incidents.forget(execution.id); }
      }
      const active = [...executions.values()].filter(execution => !finished(execution) || ['retained', 'stopping', 'unknown'].includes(execution.resource_state));
      await sampling.sample(active, activeResources(), incidents.incident, tickStartedAt);
    } catch (error) {
      const reason = error.code ?? 'collection_failed';
      // The journal can be the failed dependency. Never let reporting that
      // failure reject the detached scheduler and terminate the runtime.
      try {
        await recordAudit('diagnostic_collection_failed', { reason,
          outcome: 'unavailable', liveness: { authority: 'trusted_runtime' } });
      } catch {
        try { collectionFailed(reason); } catch { /* Diagnostics cannot terminate its process owner. */ }
      }
    } finally { busy = false; }
  }
  const timer = setInterval(() => void tick(), tickMillis); timer.unref();
  // Input is the bytes written to a live stdin; output names its stream and
  // bytes. Every byte of a live process is progress. Claude stream-json rows
  // on stdout are progress and tool boundaries for ordinary and live
  // executions alike; other ordinary output keeps the provider-trace rule.
  function observeLiveActivity(execution, kind, data, stream = 'stdout') {
    if (finished(execution) || (kind === 'output' && stream !== 'stdout' && !execution.live_input)) return;
    const observation = observationOf(execution);
    if (!liveStates.has(execution.id)) liveStates.set(execution.id, {awaiting: false, turn: false, input: '', output: ''});
    const state = liveStates.get(execution.id);
    const at = new Date(now()).toISOString();
    let progressed = Boolean(execution.live_input);
    if (kind === 'input') {
      state.awaiting = true;
      // Every Claude stdin message is a user turn; it ends with a result row.
      for (const row of liveRows(state, 'input', data)) if (row?.type === 'user') state.turn = true;
    } else {
      state.awaiting = false; // answered, e.g. a Codex handshake request
      if (stream === 'stdout') for (const row of liveRows(state, 'output', data)) {
        if (observeClaudeRow(execution, row, at)) progressed = true;
        if (!execution.live_input) continue;
        observeCodexAppServerRow(execution, row, at);
        if (row?.method === 'turn/started') state.turn = true;
        if (row?.type === 'result' || row?.method === 'turn/completed') state.turn = false;
      }
    }
    if (!progressed) return;
    progressClocks.set(execution.id, now());
    observation.last_progress_at = at;
    if (execution.status !== 'canceling') observation.observation_state = 'progressing';
  }
  return { tick, incident: incidents.incident, observeLiveActivity, sandboxOOMKills: sampling.oomKills, requestIncident(execution, reason) {
    if (closing) return;
    incidents.queueIncident(execution, reason);
    setImmediate(() => void tick());
  }, async close() {
    closing = true; clearInterval(timer);
    while (busy) await new Promise(resolve => setTimeout(resolve, 10));
  } };
}
