import { describe, expect, it } from "vitest";
import { chartPoints, readingAt, withGaps } from "./series";
import type { ComputePoint, Statistics } from "./types";

describe("Statistics series", () => {
  it("keeps missing observations as gaps and gives zero its own reading", () => {
    const minutes = 60_000;
    const points = [{ time: 0, value: 0 }, { time: minutes, value: 4 }, { time: 4 * minutes, value: 6 }];
    expect(withGaps(points, minutes)).toEqual([
      points[0], points[1], { time: 2.5 * minutes, value: null }, points[2],
    ]);
    expect(readingAt(points, 0, minutes)?.value).toBe(0);
    expect(readingAt(points, 2 * minutes, minutes)).toBeUndefined();
    expect(readingAt(points, 2 * minutes, 20 * minutes)?.time).toBe(minutes);
    expect(readingAt([{ time: 0, value: null }], 0, minutes)).toBeUndefined();
  });

  it.each([47, 59])("connects real samples across a graceful restart at second %d", finalSecond => {
    const first = 109 + finalSecond;
    const nextMinute = (Math.floor(first / 60) + 1) * 60;
    const usable = { known: 72, expected: 74 };
    const traces = chartPoints(history([
      computeAt(55, 7), computeAt(60 + finalSecond, 7, true), coldStartAt(70 + finalSecond, 8),
      { ...computeAt(first, 8), cpu_coverage: usable, memory_coverage: usable }, computeAt(nextMinute, 8),
    ]));
    for (const metric of [traces.cpu, traces.ram]) {
      expect(metric.host).toHaveLength(4);
      expect(metric.overlay).toHaveLength(4);
      expect(metric.host[2].reading).toContain("Partially measured (72/74 containers)");
      expect(withGaps(metric.host, 60_000)).toEqual(metric.host);
      expect(withGaps(metric.overlay, 60_000)).toEqual(metric.overlay);
    }
  });

  it.each([
    { stop: false, resumeAt: 124, generation: 8 },
    { stop: true, resumeAt: 124, generation: 9 },
    { stop: true, resumeAt: 240, generation: 8 },
  ])("keeps a gap after a crash, a skipped generation or a long outage", ({ stop, resumeAt, generation }) => {
    const traces = chartPoints(history([computeAt(55, 7, stop), coldStartAt(65, generation), computeAt(resumeAt, generation)]));
    for (const trace of [traces.cpu.host, traces.ram.host, traces.cpu.overlay, traces.ram.overlay]) {
      expect(trace).toHaveLength(2);
      expect(withGaps(trace, 60_000)).toHaveLength(3);
      expect(withGaps(trace, 60_000)[1].value).toBeNull();
      expect(readingAt(trace, (trace[0].time + trace[1].time) / 2, 60_000)).toBeUndefined();
    }
  });

  it("filters the selected sandbox by its own coverage", () => {
    const traces = chartPoints(history([
      { ...computeAt(10, 7), sandbox_unusable: true, sandbox_cpu_coverage: { known: 0, expected: 1 } },
      { ...coldStartAt(20, 7), sandbox_unusable: false },
      { ...computeAt(30, 7), cpu_percent: 0, memory_bytes: 0, cpu_coverage: { known: 0, expected: 0 }, memory_coverage: { known: 0, expected: 0 } },
      { ...computeAt(40, 7), cpu_percent: null, sandbox_vcpu: undefined },
    ]));
    expect(traces.cpu.host.map(point => point.value)).toEqual([10, 0]);
    expect(traces.ram.host.map(point => point.value)).toEqual([1024 / 1024 ** 3, 0]);
    expect(traces.cpu.overlay.map(point => point.time)).toEqual([Date.parse(computeAt(20, 7).captured_at), Date.parse(computeAt(30, 7).captured_at)]);
    expect(traces.ram.overlay.map(point => point.time)).toEqual(traces.cpu.overlay.map(point => point.time));
  });
});

function computeAt(seconds: number, generation: number, shutdown = false): ComputePoint {
  return {
    captured_at: new Date(Date.UTC(2026, 10, 22, 17, 15) + seconds * 1000).toISOString(),
    cpus: 4, cpu_percent: 10, memory_bytes: 1024, memory_total_bytes: 4096,
    sandbox_vcpu: 0.5, sandbox_memory_bytes: 512, manager_generation: generation, collector_shutdown: shutdown,
  };
}

function coldStartAt(seconds: number, generation: number): ComputePoint {
  return {
    ...computeAt(seconds, generation), cpu_percent: 0.0079, memory_bytes: 100, unusable: true, sandbox_unusable: true,
    cpu_coverage: { known: 1, expected: 71 }, memory_coverage: { known: 8, expected: 71 },
  };
}

function history(points: ComputePoint[]): Statistics {
  const series = { state: "live" as const, step_seconds: 60, cadence_seconds: 60 };
  return {
    from: points[0].captured_at, to: points.at(-1)!.captured_at,
    compute: { ...series, points }, filesystem: { ...series, points: [] }, sandbox_disk: { ...series, points: [] },
    sandboxes: [], shared_disk: { unknown_objects: 0 }, unknown_disk_objects: 0,
  };
}
