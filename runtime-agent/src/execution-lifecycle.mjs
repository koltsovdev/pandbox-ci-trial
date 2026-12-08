import { createHash } from 'node:crypto';
import { readFile, statfs } from 'node:fs/promises';
import { join } from 'node:path';

const terminal = status => ['succeeded', 'failed', 'canceled', 'lost'].includes(status);

// Causes the manager may give for execution.cancel; anything else (or none)
// is an ordinary user request.
export const MANAGER_CANCEL_REASONS = Object.freeze(['user_requested', 'pair_idle']);
export const managerCancelReason = value => MANAGER_CANCEL_REASONS.includes(value) ? value : 'user_requested';

// Kernel drain evidence is independent of a missing root-result receipt. A
// missing group is meaningful only in the accessible private cgroup hierarchy.
export async function confirmExecutionResourceDrain(execution, state, observe = { readFile, statfs }) {
  if (state?.resource_id !== execution.id || state.runtime_incarnation !== execution.runtime_incarnation) return false;
  const mode = execution.process_mode ?? 'execution';
  if (!['execution', 'initializer'].includes(mode) || state.mode !== mode) return false;
  const digest = createHash('sha256').update(mode+'\0'+execution.id).digest('hex').slice(0, 32);
  const group = '/workloads/pandbox-'+mode+'-'+digest;
  if (state.cgroup !== group) return false;
  try {
    if ((await observe.statfs('/sys/fs/cgroup')).type !== 0x63677270) return false;
    await observe.readFile('/sys/fs/cgroup/cgroup.controllers', 'utf8');
    try {
      const events = await observe.readFile(join('/sys/fs/cgroup', group.slice(1), 'cgroup.events'), 'utf8');
      return /^populated 0$/m.test(events);
    } catch (error) { return error.code === 'ENOENT'; }
  } catch { return false; }
}

// All methods run on the execution's serialized lifecycle queue. A receipt is
// consumed only after its projection commits; failed writes leave the previous
// public state intact and can be retried from the supervisor's durable record.
export function createExecutionLifecycle({ execution, persist, publish, seal, audit, boundary = async()=>{}, incident = ()=>{}, logger, scheduleBarrier, confirmResourceDrain }) {
  const owner = {
    rootObserved: false, outputState: null, outputBarrierCommitted: false,
    outputBarrierScheduled: false, resourceDrained: false, childClosed: false,
    streamEnds: new Set(), pollTimer: null, terminalAudited: false,
  };

  async function commit(candidate) {
    await persist(candidate);
    Object.assign(execution, candidate);
    publish();
    if (terminal(candidate.status) && !owner.terminalAudited) {
      await audit(candidate.status, candidate.reason);
      owner.terminalAudited = true;
    }
  }

  owner.applyState = async state => {
    if (!state || state.resource_id !== execution.id || state.runtime_incarnation !== execution.runtime_incarnation) return;
    const candidate = { ...execution };
    const operationReason = state.operation_reason || state.reason;
    const firstRoot = state.root_exited && !owner.rootObserved;
    if(!terminal(candidate.status)&&state.status==='stopping'&&['execution_cancelled','deadline_exceeded','runtime_stopped'].includes(operationReason)){
     candidate.status='canceling';candidate.cancel_requested_at??=state.stop_requested_at;
     candidate.pending_terminal_status=operationReason==='deadline_exceeded'?'failed':operationReason==='runtime_stopped'?'lost':'canceled';
     candidate.pending_terminal_reason=operationReason==='deadline_exceeded'?'deadline_exceeded':operationReason==='runtime_stopped'?'runtime_lost':managerCancelReason(candidate.cancel_reason);
     candidate.diagnostic_observation={...candidate.diagnostic_observation,observation_state:state.cleanup_reason==='termination_unconfirmed'?'termination_unconfirmed':'stopping'};
    }
    if (firstRoot) {
      candidate.root_ended_at = state.root_ended_at ?? null;
      candidate.exit_code = Number.isInteger(state.exit_code) ? state.exit_code : null;
      candidate.signal = state.exit_signal || null;
      candidate.started_at = state.started_at ?? candidate.started_at;
      if (!terminal(candidate.status)) {
        if (operationReason === 'execution_cancelled' || operationReason === 'deadline_exceeded') {
          const timedOut = operationReason === 'deadline_exceeded' || candidate.cancel_reason === 'deadline_exceeded';
          candidate.status = 'canceling';
          candidate.pending_terminal_status = timedOut ? 'failed' : 'canceled';
          candidate.pending_terminal_reason = timedOut ? 'deadline_exceeded' : managerCancelReason(candidate.cancel_reason);
        } else if (operationReason === 'runtime_stopped') {
          candidate.pending_terminal_status = 'lost';
          candidate.pending_terminal_reason = 'runtime_lost';
        } else if (candidate.cancel_requested_at) {
 candidate.status='canceling'; candidate.pending_terminal_status='canceled'; candidate.pending_terminal_reason=managerCancelReason(candidate.cancel_reason);
 } else if (candidate.process_mode !== 'initializer') {
          candidate.status = state.exit_code === 0 ? 'succeeded' : 'failed';
          candidate.reason = state.reason || 'payload_exited';
          candidate.finished_at = state.root_ended_at;
        }
      }
    }
    if (candidate.process_mode === 'initializer' && !terminal(candidate.status)) {
      if (operationReason === 'execution_cancelled' || operationReason === 'deadline_exceeded') {
        const timedOut = operationReason === 'deadline_exceeded' || candidate.cancel_reason === 'deadline_exceeded';
        candidate.status = 'canceling';
        candidate.pending_terminal_status = timedOut ? 'failed' : 'canceled';
        candidate.pending_terminal_reason = timedOut ? 'deadline_exceeded' : managerCancelReason(candidate.cancel_reason);
      } else if (operationReason === 'runtime_stopped' || operationReason === 'resource_lost') {
        candidate.pending_terminal_status = 'lost';
        candidate.pending_terminal_reason = operationReason === 'runtime_stopped' ? 'runtime_lost' : 'resource_lost';
      }
    }
    // Resource drain is monotonic even if a poll and a notification overlap.
    if (!owner.resourceDrained) {
      if (state.status === 'retained') candidate.resource_state = 'retained';
      if (state.status === 'stopping') { candidate.resource_state = 'stopping'; if (state.cleanup_reason === 'termination_unconfirmed') candidate.diagnostic_observation = {...candidate.diagnostic_observation,observation_state:'termination_unconfirmed'}; }
      if (state.status === 'unknown') candidate.resource_state = 'unknown';
      if (state.status === 'ended') {
        candidate.resource_state = 'drained';
        candidate.resource_ended_at = state.ended_at;
        if (!terminal(candidate.status) && (owner.rootObserved || firstRoot)) {
          candidate.status = candidate.pending_terminal_status ?? (state.exit_code === 0 ? 'succeeded' : 'failed');
          candidate.reason = candidate.pending_terminal_reason ?? (state.reason || 'payload_exited');
          candidate.finished_at = state.ended_at ?? state.root_ended_at;
        }
      }
    }
    if (state.output_barrier) {
      candidate.output_barrier = true;
      candidate.output_incomplete = Boolean(candidate.output_incomplete || state.output_incomplete || candidate.output_unavailable);
      candidate.output_pending_bytes = Number.isSafeInteger(state.output_pending_bytes) ? state.output_pending_bytes : 0;
      if (state.output_failure) candidate.output_failure = state.output_failure;
    }
    const changed = Object.keys(candidate).some(key => candidate[key] !== execution[key]);
    if (changed || firstRoot) await commit(candidate);
    if (['execution_cancelled', 'deadline_exceeded', 'runtime_stopped'].includes(operationReason)) incident(operationReason);
    if (firstRoot && operationReason === 'payload_exited' && state.exit_code !== 0) incident('unexpected_root_exit');
    if (firstRoot) {
      owner.rootObserved = true;
 await boundary("execution_root_completed",state);
      logger?.info?.('execution root completed', { execution_id: execution.id, runtime_incarnation: execution.runtime_incarnation, payload_pid: state.payload_pid, exit_code: execution.exit_code, signal: execution.signal, root_ended_at: execution.root_ended_at });
    }
    if (state.status === 'ended' && !owner.resourceDrained) {
      owner.resourceDrained = true;
 await boundary("execution_resource_drained",state);
      logger?.info?.('execution resource drained', { execution_id: execution.id, runtime_incarnation: execution.runtime_incarnation, resource_ended_at: execution.resource_ended_at });
    }
    if (state.output_barrier && !owner.outputState) owner.outputState = state;
    scheduleBarrier();
  };

  owner.applyNotification = async frame => {
    // Failed writes can carry the in-memory wait result for diagnostics. They
    // are not committed root receipts and must never release admission.
    if (['root_completed', 'output_barrier', 'resource_drained'].includes(frame?.type)) {
      await owner.applyState(frame.state);
    } else if (frame?.type === 'root_result_persist_failed' && owner.lastDiagnostic !== frame.type) {
      owner.lastDiagnostic = frame.type;
      logger?.warn?.('execution supervisor receipt uncommitted', { execution_id: execution.id, runtime_incarnation: execution.runtime_incarnation, reason: frame.error ?? 'state_write_failed' });
    }
  };

  owner.commitOutput = async () => {
    const state = owner.outputState;
    const candidate = { ...execution, output_complete: true,
      output_incomplete: Boolean(execution.output_incomplete || state?.output_incomplete || execution.output_unavailable) };
    if (candidate.output_incomplete) candidate.output_failure ||= state?.output_failure || 'output_incomplete';
    if (execution.journal) {
      candidate.earliest_cursor = execution.journal.earliest;
      candidate.latest_cursor = execution.journal.latest;
      candidate.output_truncated = execution.journal.truncated;
    }
    await commit(candidate);
    owner.outputBarrierCommitted = true;
 await boundary("execution_output_committed",state);
    logger?.info?.('execution output barrier committed', { execution_id: execution.id, runtime_incarnation: execution.runtime_incarnation, final_cursor: execution.latest_cursor, pending_bytes: execution.output_pending_bytes ?? 0, incomplete: execution.output_incomplete, reason: execution.output_failure ?? '' });
    if (terminal(execution.status) && execution.journal) await seal();
  };

  owner.childExited = async state => {
    if (state) await owner.applyState(state);
    if (owner.outputState && !owner.outputBarrierCommitted) await owner.commitOutput();
    const candidate = { ...execution };
    if (!terminal(candidate.status)) {
      incident('supervisor_exit_unconfirmed');
      candidate.status = 'lost'; candidate.reason = 'runtime_lost';
      candidate.failure = 'supervisor exited without a confirmed completion boundary';
      candidate.finished_at ??= new Date().toISOString();
    }
    if (!candidate.output_complete) {
      candidate.output_complete = true; candidate.output_incomplete = true;
      candidate.output_failure ||= 'output_barrier_missing';
    }
    const drained = owner.resourceDrained || Boolean(await confirmResourceDrain?.(state));
    candidate.resource_state = drained ? 'drained' : 'unknown';
    if (drained) {
      candidate.resource_owner_lost = false;
      candidate.resource_ended_at ??= new Date().toISOString();
    } else candidate.resource_owner_lost = true;
    await commit(candidate);
    if (drained) {
      delete execution.resource_owner_lost;
      owner.resourceDrained = true;
    }
    if (execution.journal) await seal();
  };
  return owner;
}
