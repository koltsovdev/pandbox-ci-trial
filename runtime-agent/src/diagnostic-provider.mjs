import { ProviderTraceTail, ProviderTraceDeliveryError } from './provider-trace.mjs';
import { startBoundary, endBoundary } from './execution-boundaries.mjs';
const finished = execution => ['succeeded', 'failed', 'canceled', 'lost'].includes(execution.status);
const PROVIDER_INITIALIZATION_MS = 10_000;

class DiagnosticProvider {
  constructor(options) {
    Object.assign(this, options);
    this.sources = new Map();
    this.unavailable = new Map();
  }

  // One provider_diagnostics_unavailable per execution and reason. Identical
  // repeats (per trace record or per observer tick) are only counted.
  async reportUnavailable(execution, fields) {
    const reported = this.unavailable.get(execution.id) ?? new Map();
    this.unavailable.set(execution.id, reported);
    const key = [fields.reason, fields.liveness?.phase, fields.liveness?.capability].join(':');
    const previous = reported.get(key);
    if (previous) { previous.suppressed++; return; }
    await this.recordAudit('provider_diagnostics_unavailable', fields);
    reported.set(key, { fields, suppressed: 0 });
  }

  // Before retirement, report each suppressed count once as dropped_count.
  async reportSuppressed(execution) {
    for (const entry of this.unavailable.get(execution.id)?.values() ?? []) {
      if (!entry.suppressed) continue;
      await this.recordAudit('provider_diagnostics_unavailable', { ...entry.fields, outcome: 'suppressed',
        liveness: { ...entry.fields.liveness, dropped_count: entry.suppressed } });
      entry.suppressed = 0;
    }
    this.unavailable.delete(execution.id);
  }

  source(execution) {
    if (!this.sources.has(execution.id)) this.sources.set(execution.id, {
      tail: new ProviderTraceTail(), seen: new Set(), initialized: this.now(),
    });
    return this.sources.get(execution.id);
  }

  observeProgress(execution, event) {
    const observation = execution.diagnostic_observation;
    observation.last_provider_event_at = new Date(this.now()).toISOString();
    if (!observation.last_progress_at || Date.parse(event.occurred_at) > Date.parse(observation.last_progress_at)) {
      this.progressClocks.set(execution.id, this.now());
      observation.last_progress_at = event.occurred_at;
      if (!finished(execution) && execution.status !== 'canceling') observation.observation_state = 'progressing';
    }
  }

  // The provider-reported time starts an operation, so a replayed trace keeps it.
  observeBoundaries(execution, event) {
    for (const [prefix, key, boundary] of [['inference','request_id','provider_model_request_pending'],['tool_call','nested_call_id','provider_tool_pending'],['code_cell','cell_id','provider_outer_cell_pending']]) {
      const identity = event[key];
      if (!identity || !event.phase.startsWith(prefix + '_')) continue;
      if (event.phase === prefix + '_started') startBoundary(execution, boundary, String(identity), event.occurred_at);
      if (['_completed','_failed','_cancelled','_ended'].some(suffix => event.phase === prefix + suffix)) endBoundary(execution, boundary, String(identity));
    }
  }

  async reportCapability(execution, source, event) {
    if (source.seen.has(event.phase)) return;
    await this.recordAudit('provider_diagnostics_capability', {
      resource_type: 'execution', resource_id: execution.id,
      liveness: { authority: 'provider_reported', capability: event.phase, boundary: 'provider_boundary_unobservable' },
    });
    source.seen.add(event.phase);
  }

  async reportReady(execution, event) {
    const observation = execution.diagnostic_observation;
    if (observation.provider_ready) return;
    await this.recordAudit('provider_diagnostics_ready', {
      resource_type: 'execution', resource_id: execution.id,
      liveness: { authority: 'provider_reported', capability: 'observed_rollout_trace_v1',
        boundary: 'provider_boundary_unobservable', transport: event.transport },
    });
    observation.provider_ready = true;
  }

  async providerEvent(execution, source, event) {
    const observation = execution.diagnostic_observation;
    const confirmed = event.source_sequence && event.occurred_at;
    if (confirmed) { this.observeProgress(execution, event); this.observeBoundaries(execution, event); }
    const fields = {
      resource_type: 'execution', resource_id: execution.id, outcome: event.outcome, occurred_at: event.occurred_at,
      liveness: { ...event, diagnostic_id: observation.diagnostic_id,
        deadline_at: execution.deadline_at, last_progress_at: observation.last_progress_at },
    };
    if (event.event === 'provider_diagnostics_unavailable') await this.reportUnavailable(execution, fields);
    else await this.recordAudit(event.event, fields);
    if (confirmed) { await this.reportCapability(execution, source, event); await this.reportReady(execution, event); }
  }

  async readCoverage(execution, source) {
    try {
      return await source.tail.poll(execution.provider_trace_root, event => this.providerEvent(execution, source, event));
    } catch (error) {
      if (error instanceof ProviderTraceDeliveryError) throw error;
      const observation = execution.diagnostic_observation;
      if (observation.trace_error === error.code) return;
      observation.trace_error = error.code;
      await this.reportUnavailable(execution, {
        resource_type: 'execution', resource_id: execution.id, reason: error.code ?? 'trace_read_failed',
        outcome: 'unavailable', liveness: { authority: 'provider_reported' },
      });
    }
  }

  async reportInitialization(execution, source) {
    if (execution.diagnostic_observation.provider_ready || source.initializationReported || this.now() - source.initialized <= PROVIDER_INITIALIZATION_MS) return;
    await this.reportUnavailable(execution, {
      resource_type: 'execution', resource_id: execution.id, reason: 'trace_initialization_unconfirmed', outcome: 'unavailable',
      liveness: { authority: 'provider_reported', boundary: 'provider_boundary_unobservable' },
    });
    source.initializationReported = true;
  }

  async cleanup(execution) {
    try { await this.cleanupTrace(execution.provider_trace_root); return true; }
    catch (error) {
      await this.reportUnavailable(execution, {
        resource_type: 'execution', resource_id: execution.id, reason: error.code ?? 'trace_cleanup_failed', outcome: 'unavailable',
        liveness: { authority: 'trusted_runtime', phase: 'raw_trace_cleanup' },
      });
      return false; // Retry at the existing observer cadence under the same owner.
    }
  }

  async finalize(execution, source, coverage) {
    if (coverage?.limited) await this.recordAudit('provider_trace_gap', {
      resource_type:'execution',resource_id:execution.id,reason:'terminal_scan_budget_unconfirmed',outcome:'detected',
      liveness:{authority:'provider_reported',phase:'terminal_scan_budget_unconfirmed'},
    });
    await source.tail.finalize(event => this.providerEvent(execution, source, event));
    if (!await this.cleanup(execution)) return;
    source.cleaned = true;
    await this.resolve(execution);
  }

  async resolve(execution) {
    await this.reportSuppressed(execution);
    await this.recordAudit('diagnostic_incident_resolved', {
      resource_type: 'execution', resource_id: execution.id, reason: execution.reason, outcome: execution.status,
      liveness: { authority: 'trusted_runtime', diagnostic_id: execution.diagnostic_observation.diagnostic_id },
    });
    execution.diagnostic_observation.trace_finalized = true;
    this.sources.delete(execution.id); this.resolved(execution.id);
  }

  async pollTrace(execution) {
    if (!execution.provider_trace_root || execution.diagnostic_observation.trace_finalized) return;
    const source = this.source(execution);
    // Cleanup is irreversible. Keep its successful outcome while retrying only
    // the unacknowledged audit; the removed trace root must never be reopened.
    if (source.cleaned) return this.resolve(execution);
    const coverage = await this.readCoverage(execution, source);
    await this.reportInitialization(execution, source);
    if (finished(execution)) await this.finalize(execution, source, coverage);
  }
}

export function createDiagnosticProvider(options) {
  const provider = new DiagnosticProvider(options);
  return { pollTrace: execution => provider.pollTrace(execution) };
}
