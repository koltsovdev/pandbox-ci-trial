import { useMemo, useState } from "react";
import type { Session, TerminalResource } from "../../api";
import { Button } from "../../ui/Button";
import type { WorkspaceCoordinator } from "../../workspaceStream";
import { identifySandboxReadings, SandboxUsageTable, sandboxSeriesLabel } from "./SandboxUsageTable";
import { StatisticsCharts } from "./StatisticsCharts";
import { useStatistics } from "./useStatistics";
import { statisticsRanges, type StatisticsRange } from "./types";
import type { StatisticsCursor } from "./useStatisticsCursor";
import "./Statistics.css";

export function StatisticsPanel({ sessions, tabs, workspace }: { sessions: Session[]; tabs: Record<string, TerminalResource[]>; workspace?: WorkspaceCoordinator }) {
  const [range, setRange] = useState<StatisticsRange>("1h");
  const [selected, setSelected] = useState<string>();
  const [cursor, setCursor] = useState<StatisticsCursor | null>(null);
  const { latest, history, storage, setStorage, readFailed, receivedAt } = useStatistics(workspace, range, selected);
  const sandboxes = useMemo(() => identifySandboxReadings(latest?.sandboxes ?? [], sessions, tabs), [latest, sessions, tabs]);
  const selection = sandboxes.find(row => row.id === selected);
  const seriesLabel = selection && sandboxSeriesLabel(selection);
  const hasReadings = Boolean(latest?.current_compute || latest?.current_disk || latest?.sandbox_disk.last_good_at);
  const hasInventory = latest?.current_compute && (latest.current_compute.inventory_at || latest.current_compute.cpu_percent != null);
  const running = hasInventory ? latest?.sandboxes.filter(row => row.compute).length : undefined;
  const total = latest && hasReadings ? latest.sandboxes.length : sessions.length;

  return (
    <div className="statistics-design">
      <StatisticsControls range={range} seriesLabel={seriesLabel} running={running} total={total}
        selectRange={item => { setRange(item); setCursor(null); }} />
      {(range === "7d" || range === "30d") && (
        <p className="statistics-range-note">This range uses one CPU and RAM sample per 5 minutes. Short spikes between samples can be missed. History fills from deployment onward.</p>
      )}
      <StatisticsCharts latest={latest} history={history} range={range} selection={seriesLabel} cursor={cursor} onCursorChange={setCursor}
        storage={storage} onStorageChange={setStorage} readFailed={readFailed} receivedAt={receivedAt} />
      <SandboxUsageTable rows={sandboxes} selected={selection?.id} select={id => { setSelected(id); setCursor(null); }}
        hasReadings={hasReadings} hasCompute={Boolean(hasInventory)}
        staleDiskAt={latest?.sandbox_disk.state === "stale" ? latest.sandbox_disk.last_good_at : undefined} />
    </div>
  );
}

function StatisticsControls({ range, seriesLabel, running, total, selectRange }: {
  range: StatisticsRange;
  seriesLabel?: string;
  running?: number;
  total: number;
  selectRange(range: StatisticsRange): void;
}) {
  return (
    <div className="statistics-heading">
      <div className="statistics-context">
        <span>{total} {total === 1 ? "sandbox" : "sandboxes"}{running === undefined ? "" : ` · ${running} running`}</span>
        {seriesLabel && <span className="statistics-series">{seriesLabel}</span>}
      </div>
      <div className="statistics-periods" role="group" aria-label="Time range">
        {statisticsRanges.map(item => (
          <Button key={item} variant="secondary" aria-pressed={range === item} onClick={() => selectRange(item)}>{item}</Button>
        ))}
      </div>
    </div>
  );
}
