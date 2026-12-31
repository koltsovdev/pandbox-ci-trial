import { emitSnapshot, snapshotProjection } from './resource-diagnostics.mjs';
import { projectProcessInventory } from './process-inventory-delta.mjs';
const INTENSE_WINDOW_MS = 60_000;
const INTENSE_SAMPLE_MS = 5_000;
const BASELINE_SAMPLE_MS = 30_000;
const INVENTORY_SAMPLE_MS = 30_000;
// A sampling gap is reported when the lag exceeds three expected periods.
const GAP_PERIODS = 3;

class DiagnosticSampling {
  constructor(options) {
    Object.assign(this, options);
    this.previousProcesses = new Map();
    this.lastBaseline = 0; this.lastInventory = 0; this.intenseUntil = 0; this.lastDenials = null;
    // Sampler self-observation. `lastStart` is null on the first run and after
    // an idle period, so neither counts as a gap.
    this.lastStart = null; this.lastCadence = null; this.lastEmitMillis = undefined; this.skippedTicks = 0;
  }

  async observeDenials(active, incident) {
    const denials = await this.readDenials().catch(() => NaN);
    if (this.lastDenials !== null && Number.isFinite(denials) && denials > this.lastDenials) {
      if (active.length) for (const execution of active) await incident(execution, 'workload_pid_denial');
      else await emitSnapshot(await this.snapshot({ role: this.role }), this.recordAudit, { reason: 'workload_pid_denial' });
    }
    if (Number.isFinite(denials)) this.lastDenials = denials;
  }

  // The interval is measured between sample starts, so it includes every await
  // that held the shared diagnostics tick (incident drain, trace polls, the
  // previous snapshot and its durable append). `skipped_ticks` counts tick
  // attempts (timer or incident request) refused by that busy tick since the
  // previous sample: zero with a long interval means the timer itself did not
  // run (process or engine stalled), not a stuck collection or journal write.
  async collectBaseline(tickStartedAt) {
    const cadence = this.now() < this.intenseUntil ? INTENSE_SAMPLE_MS : BASELINE_SAMPLE_MS;
    if (this.now() - this.lastBaseline < cadence) return;
    const started = this.now(), skipped = this.skippedTicks;
    this.lastBaseline = started; this.skippedTicks = 0;
    const inventory = started - this.lastInventory >= INVENTORY_SAMPLE_MS;
    if (inventory) this.lastInventory = started;
    const sample = await this.snapshot({ inventory, role: this.role });
    // The sandbox's own hierarchical oom_kill count, kept for the keepalive.
    const kills = sample.groups?.find(group => group.group === 'sandbox')?.fields?.['memory.events']?.oom_kill;
    this.oomKills = Number.isSafeInteger(kills) && kills >= 0 ? kills : undefined;
    if (inventory) this.previousProcesses = projectProcessInventory(sample, this.previousProcesses, this.now());
    // An intentional cadence change is not a gap: expect the longer of the
    // period chosen at the previous sample and the current one.
    const expected = Math.max(cadence, this.lastCadence ?? cadence);
    const interval = this.lastStart === null ? undefined : Math.max(0, Math.round(started - this.lastStart));
    sample.sampling = { sample_expected_interval_ms: expected, sample_interval_ms: interval ?? 'unavailable',
      tick_lag_ms: interval === undefined ? 'unavailable' : Math.max(0, interval - expected),
      sample_duration_ms: Math.max(0, Math.round(this.now() - started)), skipped_ticks: skipped,
      tick_busy_ms: Number.isFinite(tickStartedAt) ? Math.max(0, Math.round(started - tickStartedAt)) : 'unavailable',
      previous_emit_duration_ms: this.lastEmitMillis ?? 'unavailable',
      ...(interval === undefined ? { continuity: this.lastCadence === null ? 'first_sample' : 'resumed_after_idle' } : {}) };
    const previousStart = this.lastStart;
    this.lastStart = started; this.lastCadence = cadence;
    if (interval !== undefined && interval - expected > GAP_PERIODS * expected) {
      // Pressure right after the uncovered interval rides on the gap event.
      const { projection, projection_unavailable } = snapshotProjection(sample);
      await this.recordAudit('diagnostic_sampling_gap', { reason: 'sampling_gap', outcome: 'detected',
        liveness: { authority: 'trusted_runtime', phase: 'resource_sampling', uncovered_interval: 'bounded',
          uncovered_from: new Date(previousStart).toISOString(), uncovered_until: new Date(started).toISOString(),
          captured_at: sample.captured_at, projection, projection_unavailable } });
    }
    const emitStarted = this.now();
    await emitSnapshot(sample, this.recordAudit, { reason: 'periodic' });
    this.lastEmitMillis = Math.max(0, Math.round(this.now() - emitStarted));
  }

  async sample(active, resourcesActive, incident, tickStartedAt) {
    if (!active.length && !resourcesActive) { this.lastStart = null; this.lastEmitMillis = undefined; this.skippedTicks = 0; return; }
    await this.observeDenials(active, incident);
    await this.collectBaseline(tickStartedAt);
  }
}

export function createDiagnosticSampling(options) {
  const sampling = new DiagnosticSampling(options);
  return {
    sample: (active, resourcesActive, incident, tickStartedAt) => sampling.sample(active, resourcesActive, incident, tickStartedAt),
    skippedTick() { sampling.skippedTicks++; },
    intensify() { sampling.intenseUntil = sampling.now() + INTENSE_WINDOW_MS; },
    oomKills: () => sampling.oomKills,
  };
}
