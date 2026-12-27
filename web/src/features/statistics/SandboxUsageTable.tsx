import { useMemo, useRef, useState, type CSSProperties, type Ref } from "react";
import type { Session, TerminalResource } from "../../api";
import { SandboxBadge } from "../../WorkspaceChrome";
import { apiSessionTitle } from "../../sessionTitle";
import { Button } from "../../ui/Button";
import { DateTime } from "../../ui/DateTime";
import { formatCount } from "../../ui/formatNumber";
import { SettingsGroup } from "../../ui/SettingsGroup";
import type { Metric } from "./StatisticsChart";
import { attributedText, coverageText, gib, vcpuAmount } from "./series";
import type { MetricCoverage, SandboxReading } from "./types";

const previewRows = 5;
const metrics = { cpu: "CPU", ram: "RAM", disk: "Disk" } as const;
type Sort = { metric: Metric; descending: boolean };
type IdentifiedReading = SandboxReading & { session: Session; title: string };

export function identifySandboxReadings(readings: SandboxReading[], sessions: Session[], tabs: Record<string, TerminalResource[]>) {
  const byID = new Map(sessions.map(session => [session.id, session]));
  return readings.flatMap(reading => {
    const session = byID.get(reading.id);
    return session ? [{ ...reading, session, title: sandboxTitle(session, tabs[session.id] ?? []) }] : [];
  });
}

function sandboxTitle(session: Session, terminals: TerminalResource[]) {
  if (session.launch_mode === "headless") return apiSessionTitle(session);
  const first = terminals.find(terminal => terminal.operation_id === session.initial_terminal?.operation_id) ?? terminals[0];
  return first?.title || session.repository_path?.split("/").at(-1) || "Sandbox";
}

export function sandboxSeriesLabel(row: IdentifiedReading) {
  return [row.title, row.session.display_identity?.name].filter(Boolean).join(" · ");
}

/** Opening a sandbox from the table. App decides whether navigation is accepted. */
export type SandboxNavigation = { open(session: Session): boolean };
/** The selected sandbox, whose series the charts show. */
export type SandboxSelection = { id?: string; select(id: string | undefined): void };
/** Running is unknown without a compute inventory. */
export type SandboxCounts = { running?: number; total: number };
export type SandboxReadingState = { hasReadings: boolean; hasCompute: boolean; staleDiskAt?: string };

export function sandboxCountText({ running, total }: SandboxCounts) {
  const sandboxes = formatCount(total, "sandbox", "sandboxes");
  return running === undefined ? sandboxes : `${running} of ${sandboxes} running`;
}

export function SandboxUsageTable({ rows, counts, selection, navigation, readings }: {
  rows: IdentifiedReading[];
  counts: SandboxCounts;
  selection: SandboxSelection;
  navigation: SandboxNavigation;
  readings: SandboxReadingState;
}) {
  const [expanded, setExpanded] = useState(false);
  const [sort, setSort] = useState<Sort>({ metric: "cpu", descending: true });
  const buttons = useRef(new Map<string, HTMLButtonElement>());
  const ordered = useMemo(() => [...rows].sort((a, b) => compareReadings(a, b, sort)), [rows, sort]);

  const selected = selection.id ? rows.find(row => row.id === selection.id) : undefined;
  const preview = expanded ? ordered : ordered.slice(0, previewRows);
  const visible = selected && !preview.includes(selected) ? [...preview, selected] : preview;
  const clear = () => {
    if (!selected) return;
    // A selected row past the preview leaves the table with its selection.
    // Focus stays on a row that remains visible: the last one of the preview.
    const target = preview.includes(selected) ? selected : preview.at(-1);
    selection.select(undefined);
    if (target) buttons.current.get(target.id)?.focus();
  };

  return (
    <section className="statistics-sandboxes" aria-label="Sandbox usage">
      <SandboxUsageHeader counts={counts} staleDiskAt={readings.staleDiskAt}
        selected={selected && { open: () => navigation.open(selected.session), clear }} />
      {readings.hasReadings && ordered.length > 0 ? (
        <SettingsGroup className="statistics-table">
          <table>
            <thead><tr>
              <th scope="col">Sandbox</th>
              {(Object.keys(metrics) as Metric[]).map(metric => (
                <th key={metric} scope="col" aria-sort={sort.metric === metric ? sort.descending ? "descending" : "ascending" : undefined}>
                  <Button variant="secondary" data-sort={metric} aria-label={metrics[metric]} onClick={() => setSort({ metric, descending: sort.metric !== metric || !sort.descending })}>
                    {metrics[metric]}
                  </Button>
                </th>
              ))}
            </tr></thead>
            <tbody>
              {visible.map(row => (
                <SandboxUsageRow key={row.id} row={row} selected={selection.id === row.id} hasCompute={readings.hasCompute}
                  onSelect={() => selection.select(selection.id === row.id ? undefined : row.id)}
                  buttonRef={button => { if (button) buttons.current.set(row.id, button); else buttons.current.delete(row.id); }} />
              ))}
            </tbody>
          </table>
          {ordered.length > previewRows && <Button variant="link" className="statistics-expand" aria-expanded={expanded}
            onClick={() => setExpanded(!expanded)}>
            {expanded ? "Show fewer" : `Show all ${ordered.length} sandboxes`}
          </Button>}
        </SettingsGroup>
      ) : <p className="statistics-empty">{readings.hasReadings ? "No sandboxes yet." : "Sandbox metrics are unavailable."}</p>}
    </section>
  );
}

function SandboxUsageHeader({ counts, staleDiskAt, selected }: {
  counts: SandboxCounts;
  staleDiskAt?: string;
  selected?: { open(): void; clear(): void };
}) {
  return (
    <header>
      <div className="statistics-context">
        <h3>Sandboxes</h3>
        <span>{sandboxCountText(counts)}</span>
      </div>
      {staleDiskAt && <p className="statistics-stream-status">Disk last measured <DateTime value={staleDiskAt} /></p>}
      {selected && <div className="statistics-selection">
        <Button variant="link" onClick={selected.open}>Open sandbox</Button>
        <Button className="statistics-clear" variant="link" onClick={selected.clear}>Clear selection</Button>
      </div>}
    </header>
  );
}

function SandboxUsageRow({ row, selected, hasCompute, onSelect, buttonRef }: {
  row: IdentifiedReading;
  selected: boolean;
  hasCompute: boolean;
  onSelect(): void;
  buttonRef: Ref<HTMLButtonElement>;
}) {
  return (
    <tr className={selected ? "statistics-selected" : undefined} onClick={onSelect}>
      <th scope="row">
        <Button variant="secondary" className="statistics-sandbox" aria-pressed={selected}
          aria-label={sandboxSeriesLabel(row)}
          ref={buttonRef}
          style={{ "--sandbox-color": row.session.display_identity?.background ?? "var(--color-muted)" } as CSSProperties}>
          <span className="statistics-sandbox-mark" aria-hidden="true">{[...row.title][0]}</span>
          <span className="statistics-sandbox-label">
            <span className="statistics-sandbox-title" dir="auto" title={row.title}>{row.title}</span><SandboxBadge sandbox={row.session} />
            {hasCompute && !row.compute && <small>Stopped</small>}
          </span>
        </Button>
      </th>
      <ComputeCell value={row.compute?.vcpu} format={vcpuAmount} coverage={row.compute?.cpu_coverage} />
      <ComputeCell value={row.compute?.memory_bytes} format={gib} coverage={row.compute?.memory_coverage} />
      <td className={row.disk?.bytes === undefined ? "statistics-unmeasured" : undefined}>
        {attributedText(row.disk)}
        {row.disk?.bytes !== undefined && row.disk.unknown_objects > 0 && <small>Partially measured</small>}
      </td>
    </tr>
  );
}

function ComputeCell({ value, format, coverage }: { value?: number | null; format(value: number): string; coverage?: MetricCoverage }) {
  return (
    <td className={value == null ? "statistics-unmeasured" : undefined} title={coverageText(coverage)}>
      {value == null ? "—" : format(value)}
      {coverage && coverage.known < coverage.expected && <small>{coverageText(coverage)}</small>}
    </td>
  );
}

function sortValue(row: SandboxReading, metric: Metric) {
  if (metric === "cpu") return row.compute?.vcpu ?? undefined;
  if (metric === "ram") return row.compute?.memory_bytes ?? undefined;
  return row.disk?.bytes;
}

function compareReadings(a: IdentifiedReading, b: IdentifiedReading, { metric, descending }: Sort) {
  const left = sortValue(a, metric);
  const right = sortValue(b, metric);
  if (left === right) return a.title.localeCompare(b.title) || a.id.localeCompare(b.id);
  if (left === undefined) return 1;
  if (right === undefined) return -1;
  return (left - right) * (descending ? -1 : 1);
}
