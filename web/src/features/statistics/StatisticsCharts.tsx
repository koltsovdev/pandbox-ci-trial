import { useMemo, useState, type ReactNode } from "react";
import { formatNumber } from "../../ui/formatNumber";
import { DiskAccounting } from "./DiskAccounting";
import { DiskUsageMeter } from "./DiskUsageMeter";
import { StatisticsChart } from "./StatisticsChart";
import { axisCapacity, bytesToGiB, chartPoints, gib } from "./series";
import { rangeMilliseconds, type MetricCoverage, type Statistics, type StatisticsRange, type StorageView } from "./types";
import type { StatisticsCursor } from "./useStatisticsCursor";

/** CPU and RAM, then children (the sandbox table), then disk and its accounting. */
export function StatisticsCharts({ latest, history, range, selection, cursor, onCursorChange, storage, onStorageChange, readFailed, receivedAt, children }: {
  latest?: Statistics;
  history?: Statistics;
  range: StatisticsRange;
  selection?: string;
  cursor: StatisticsCursor | null;
  onCursorChange(cursor: StatisticsCursor | null): void;
  storage?: StorageView;
  onStorageChange(view: StorageView): void;
  readFailed: boolean;
  receivedAt?: number;
  children?: ReactNode;
}) {
  const [initialTime] = useState(() => Date.now());
  const points = useMemo(() => chartPoints(history), [history]);
  const disk = latest?.current_disk;
  const compute = latest?.current_compute;
  const cpu = compute?.cpu_percent;
  const ram = compute?.memory_bytes;
  const currentUsable = compute && !compute.unusable && cpu != null && ram != null;
  const timing = latest && compute && receivedAt !== undefined
    ? { capturedAt: compute.captured_at, serverAt: Date.parse(latest.to), receivedAt }
    : undefined;
  const lastComputeAt = readFailed || latest?.compute.state === "stale" ? latest?.compute.last_good_at : undefined;
  const to = history ? Date.parse(history.to) : latest ? Date.parse(latest.to) : initialTime;
  const window: [number, number] = [history ? Date.parse(history.from) : to - rangeMilliseconds[range], to];
  const chart = { window, range, cursor, onCursorChange, selection };
  const computeStep = (history?.compute.step_seconds ?? latest?.compute.cadence_seconds ?? 0) * 1000;
  const diskStep = (history?.filesystem.step_seconds ?? latest?.filesystem.cadence_seconds ?? 0) * 1000;
  const sandboxDiskStep = (history?.sandbox_disk.step_seconds ?? latest?.sandbox_disk.cadence_seconds ?? 0) * 1000;

  return (
    <>
      <div className="statistics-compute">
        <StatisticsChart metric="cpu" timing={timing} lastMeasuredAt={lastComputeAt} {...chart}
          host={{ points: points.cpu.host, step: computeStep }} overlay={{ points: points.cpu.overlay, step: computeStep }}
          capacity={100} available={Boolean(currentUsable || points.cpu.host.length || points.cpu.overlay.length)} coverage={compute?.cpu_coverage}
          reading={currentUsable ? `${partialPrefix(compute.cpu_coverage)}${Math.round(cpu)}% of ${compute.cpus} vCPU` : "—"} />
        <StatisticsChart metric="ram" timing={timing} lastMeasuredAt={lastComputeAt} {...chart}
          host={{ points: points.ram.host, step: computeStep }} overlay={{ points: points.ram.overlay, step: computeStep }}
          capacity={axisCapacity(compute?.memory_total_bytes, points.ram.host)} coverage={compute?.memory_coverage}
          available={Boolean(currentUsable || points.ram.host.length || points.ram.overlay.length)}
          reading={currentUsable ? `${partialPrefix(compute.memory_coverage)}${bytesToGiB(ram).toFixed(1)} / ${formatNumber(bytesToGiB(compute.memory_total_bytes))} GiB` : "—"} />
      </div>
      {children}
      <div className="statistics-disk">
        <StatisticsChart metric="disk" {...chart}
          host={{ points: points.disk.host, step: diskStep, state: latest?.filesystem.state, lastGoodAt: latest?.filesystem.last_good_at }}
          overlay={{ points: points.disk.overlay, step: sandboxDiskStep, state: latest?.sandbox_disk.state, lastGoodAt: latest?.sandbox_disk.last_good_at }}
          capacity={axisCapacity(disk?.total_bytes, points.disk.host, points.disk.overlay)}
          available={Boolean(disk || points.disk.host.length || points.disk.overlay.some(point => point.value !== null))}
          reading={disk ? `${gib(disk.used_bytes)} of ${gib(disk.total_bytes)} used` : "—"}>
          <DiskUsageMeter usage={storage?.breakdown?.usage} />
        </StatisticsChart>
        <DiskAccounting latest={latest} storage={storage} onStorageChange={onStorageChange} />
      </div>
    </>
  );
}

function partialPrefix(coverage?: MetricCoverage) {
  return coverage && coverage.known < coverage.expected ? "≥ " : "";
}
