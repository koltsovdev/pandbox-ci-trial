import { randomUUID } from 'node:crypto';
import { readFile } from 'node:fs/promises';
import { join } from 'node:path';
import { emitSnapshot } from './resource-diagnostics.mjs';

export function createDiagnosticIncidents({ recordAudit, stateDir, snapshot, role, now, intensify }) {
  const incidents = new Map(), pendingIncidents = new Map();
  function queueIncident(execution, reason) {
    let entry = pendingIncidents.get(execution.id);
    if (!entry) {
      entry = { execution, reasons: new Set(), snapshots: new Map() };
      pendingIncidents.set(execution.id, entry);
    }
    entry.reasons.add(reason);
    return entry;
  }

  async function incident(execution, reason) {
    const observation = execution.diagnostic_observation ??= {};
    let reasons = incidents.get(execution.id);
    if (!reasons) { reasons = new Set(); incidents.set(execution.id, reasons); }
    if (reasons.has(reason)) return;
    const pending = queueIncident(execution, reason);
    if (!observation.diagnostic_id) {
      observation.diagnostic_id = randomUUID(); intensify();
    }
    if (!pending.snapshots.has(reason)) pending.snapshots.set(reason, await captureIncident(execution));
    await recordAudit('diagnostic_incident', {
      resource_type: 'execution', resource_id: execution.id, reason, outcome: 'detected',
      liveness: { authority: 'trusted_runtime', diagnostic_id: observation.diagnostic_id,
        deadline_at: execution.deadline_at, last_progress_at: observation.last_progress_at },
    });
    await emitSnapshot(pending.snapshots.get(reason), recordAudit, {
      diagnosticID: observation.diagnostic_id, executionID: execution.id, reason,
    });
    // An incident is handled only after its evidence is durably accepted.
    // Failed collection/appends retain the original snapshot through drain.
    reasons.add(reason);
    pending.snapshots.delete(reason);
    pending.reasons.delete(reason);
    if (!pending.reasons.size) pendingIncidents.delete(execution.id);
  }

  async function captureIncident(execution) {
    const observation = execution.diagnostic_observation;
    const evidence = await snapshot({ role });
    const receipt = await readFile(join(stateDir, 'supervisors', execution.id + '.json'), 'utf8')
      .then(JSON.parse).catch(error => ({ unavailable: error.code ?? 'state_read_failed' }));
    evidence.receipt = {
      authority: 'trusted_supervisor', resource_id: receipt.resource_id, runtime_incarnation: receipt.runtime_incarnation,
      supervisor_pid: receipt.supervisor_pid, payload_pid: receipt.payload_pid, payload_start_ticks: receipt.payload_start,
      cgroup: receipt.cgroup, deadline_at: receipt.deadline_at, stop_requested_at: receipt.stop_requested_at,
      started_at: receipt.started_at, root_ended_at: receipt.root_ended_at, ended_at: receipt.ended_at,
      exit_code: receipt.exit_code, exit_signal: receipt.exit_signal, operation_reason: receipt.operation_reason,
      root_exited: receipt.root_exited, reason: receipt.reason, status: receipt.status,
      cleanup_reason: receipt.cleanup_reason, output_barrier: receipt.output_barrier,
      output_pending_bytes: receipt.output_pending_bytes, latest_cursor: execution.latest_cursor,
      unavailable: receipt.unavailable,
    };
    evidence.runtime_pid = process.pid;
    evidence.accepted_at = execution.accepted_at;
    evidence.deadline_at = execution.deadline_at;
    evidence.remaining_budget_ms = execution.deadline_at ? Math.max(0, Date.parse(execution.deadline_at) - now()) : undefined;
    evidence.last_progress_at = observation.last_progress_at;
    evidence.pending_boundary = observation.pending_boundary;
    return evidence;
  }

  return { incident, queueIncident, forget: id => incidents.delete(id), async drain() {
    for (const [id, entry] of pendingIncidents) {
      for (const reason of entry.reasons) {
        await incident(entry.execution, reason);
        entry.reasons.delete(reason);
      }
      if (!entry.reasons.size) pendingIncidents.delete(id);
    }
  } };
}
