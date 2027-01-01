import type { AttributedUsage, ComputePoint, MetricCoverage, Statistics } from "./types";

export type PlotPoint = { time: number; value: number | null; reading?: string; breakBefore?: boolean };

const gapThresholdInSteps = 1.55;
const nearestReadingToleranceInSteps = 0.55;

export function withGaps(points: PlotPoint[], step: number) {
  const result: PlotPoint[] = [];
  for (const point of points) {
    const previous = result.at(-1);
    if (previous && (point.breakBefore || point.time - previous.time > step * gapThresholdInSteps)) {
      result.push({ time: (point.time + previous.time) / 2, value: null });
    }
    result.push(point);
  }
  return result;
}

export function readingAt(points: PlotPoint[], time: number, step: number) {
  let left = 0;
  let right = points.length;
  while (left < right) {
    const middle = Math.floor((left + right) / 2);
    if (points[middle].time < time) left = middle + 1;
    else right = middle;
  }
  const before = points[left - 1];
  const after = points[left];
  if (before && after?.breakBefore && time < after.time) return undefined;
  const previousDistance = before ? time - before.time : Infinity;
  const nextDistance = after ? after.time - time : Infinity;
  const nearest = previousDistance <= nextDistance ? before : after;
  return nearest && Math.min(previousDistance, nextDistance) <= step * nearestReadingToleranceInSteps && nearest.value !== null
    ? nearest
    : undefined;
}

export const bytesToGiB = (bytes: number) => bytes / 1024 ** 3;
export const gib = (bytes: number) => `${bytesToGiB(bytes).toFixed(1)} GiB`;
export const vcpu = (value: number) => `${value.toFixed(2)} vCPU`;
// CPU in the Resources summary and its sandbox table: one unit and precision.
const vcpuNumber = new Intl.NumberFormat("en-US", { maximumFractionDigits: 2 });
export const formatVCPU = (value: number) => vcpuNumber.format(value);
export const vcpuAmount = (value: number) => `${formatVCPU(value)} vCPU`;

export function coverageText(coverage?: MetricCoverage) {
  if (!coverage || coverage.expected === 0) return undefined;
  const label = coverage.known === 0 ? "Not measured" : coverage.known < coverage.expected ? "Partially measured" : "Measured";
  return `${label} (${coverage.known}/${coverage.expected} ${coverage.expected === 1 ? "container" : "containers"})`;
}

function partialReading(reading: string, coverage?: MetricCoverage) {
  return coverage && coverage.known < coverage.expected ? `${reading} · ${coverageText(coverage)}` : reading;
}

export function attributedText(usage?: AttributedUsage) {
  return usage?.bytes === undefined ? "Not measured" : `${usage.unknown_objects ? "≥ " : ""}${gib(usage.bytes)}`;
}

export function axisCapacity(bytes: number | undefined, ...traces: PlotPoint[][]) {
  const peak = Math.max(bytes === undefined ? 0 : bytesToGiB(bytes), ...traces.flatMap(points => points.map(point => point.value ?? 0)));
  return peak > 0 ? peak : undefined;
}

export function chartPoints(history?: Statistics) {
  const result = { cpu: { host: [] as PlotPoint[], overlay: [] as PlotPoint[] }, ram: { host: [] as PlotPoint[], overlay: [] as PlotPoint[] }, disk: { host: [] as PlotPoint[], overlay: [] as PlotPoint[] } };
  let previous: ComputePoint | undefined;
  let hostBreak = false;
  let sandboxBreak = false;
  for (const point of history?.compute.points ?? []) {
    const breakBefore = previous?.manager_generation !== undefined && point.manager_generation !== undefined &&
      previous.manager_generation !== point.manager_generation &&
      (!previous.collector_shutdown || point.manager_generation !== previous.manager_generation + 1);
    previous = point;
    const time = Date.parse(point.captured_at);
    hostBreak ||= breakBefore;
    sandboxBreak ||= breakBefore;
    if (!point.unusable && point.cpu_percent != null && point.memory_bytes != null) {
      result.cpu.host.push({ time, breakBefore: hostBreak, value: point.cpu_percent, reading: partialReading(`${Math.round(point.cpu_percent)}%`, point.cpu_coverage) });
      result.ram.host.push({ time, breakBefore: hostBreak, value: bytesToGiB(point.memory_bytes), reading: partialReading(gib(point.memory_bytes), point.memory_coverage) });
      hostBreak = false;
    }
    if (!point.sandbox_unusable && point.sandbox_vcpu != null && point.sandbox_memory_bytes != null && point.cpus > 0) {
      result.cpu.overlay.push({ time, breakBefore: sandboxBreak, value: point.sandbox_vcpu / point.cpus * 100, reading: partialReading(vcpu(point.sandbox_vcpu), point.sandbox_cpu_coverage) });
      result.ram.overlay.push({ time, breakBefore: sandboxBreak, value: bytesToGiB(point.sandbox_memory_bytes), reading: partialReading(gib(point.sandbox_memory_bytes), point.sandbox_memory_coverage) });
      sandboxBreak = false;
    }
  }
  for (const point of history?.filesystem.points ?? []) {
    if (!point.filesystem) continue;
    const bytes = point.filesystem.used_bytes;
    result.disk.host.push({ time: Date.parse(point.captured_at), value: bytesToGiB(bytes), reading: gib(bytes) });
  }
  for (const point of history?.sandbox_disk.points ?? []) {
    result.disk.overlay.push({
      time: Date.parse(point.captured_at),
      value: point.sandbox?.bytes === undefined ? null : bytesToGiB(point.sandbox.bytes),
      reading: attributedText(point.sandbox),
    });
  }
  return result;
}
