import { useId, useMemo, useState, type ReactNode } from "react";
import { CartesianGrid, Line, LineChart, ReferenceDot, ReferenceLine, ResponsiveContainer, XAxis, YAxis } from "recharts";
import { useDateTime } from "../../ui/DateTime";
import { formatNumber } from "../../ui/formatNumber";
import { ComputeReading, type ComputeReadingTime } from "./ComputeReading";
import { StatisticsReadout } from "./StatisticsReadout";
import { withGaps, type PlotPoint } from "./series";
import { statisticsPlotInsets, useStatisticsCursor, type PlotTrace, type StatisticsCursor } from "./useStatisticsCursor";
import type { MetricCoverage, StatisticsRange } from "./types";

export type Metric = "cpu" | "ram" | "disk";

const metricLabels = {
  cpu: { title: "CPU", label: "Docker Engine load" },
  ram: { title: "RAM", label: "Docker Engine memory" },
  disk: { title: "Disk", label: "Docker filesystem · space used" },
};

type ChartProps = {
  metric: Metric;
  window: [number, number];
  range: StatisticsRange;
  host: PlotTrace;
  overlay: PlotTrace;
  selection?: string;
  cursor: StatisticsCursor | null;
  onCursorChange(cursor: StatisticsCursor | null): void;
  capacity: number | undefined;
  reading: string;
  available: boolean;
  /** One sandbox's own chart, as About sandbox shows it: no page heading or
   * time-zone label, and CPU in vCPU rather than percent of the host. */
  variant?: "sandbox";
};

export function StatisticsChart({ children, coverage, timing, lastMeasuredAt, ...plot }: ChartProps & {
  children?: ReactNode;
  coverage?: MetricCoverage;
  timing?: ComputeReadingTime;
  lastMeasuredAt?: string;
}) {
  const { metric, reading, host, overlay, selection } = plot;
  const { title, label } = metricLabels[metric];
  const { formatDateTime } = useDateTime();

  return (
    <article className="statistics-metric" data-metric={metric} data-variant={plot.variant}>
      {plot.variant !== "sandbox" && <div className="statistics-metric-heading">
        <div><h3>{title}</h3><p>{label}</p></div>
        {timing ? <ComputeReading value={reading} coverage={coverage} timing={timing} /> :
          <strong className="statistics-reading">{reading}</strong>}
      </div>}
      {children}
      <StatisticsPlot {...plot} />
      {lastMeasuredAt && <p className="statistics-stream-status">Last measured {formatDateTime(lastMeasuredAt)}</p>}
      {metric === "disk" && <DiskStreamStatus host={host} overlay={overlay} selected={Boolean(selection)} />}
    </article>
  );
}

function DiskStreamStatus({ host, overlay, selected }: { host: PlotTrace; overlay: PlotTrace; selected: boolean }) {
  const { formatDateTime } = useDateTime();
  return (
    <>
      {host.state === "stale" && (
        <p className="statistics-stream-status">Filesystem last updated {formatDateTime(host.lastGoodAt)}.</p>
      )}
      {selected && overlay.state && overlay.state !== "live" && (
        <p className="statistics-stream-status">{overlay.lastGoodAt ? `Sandbox disk last measured ${formatDateTime(overlay.lastGoodAt)}.` : "Sandbox disk usage hasn’t been measured yet."}</p>
      )}
    </>
  );
}

function StatisticsPlot(plot: ChartProps) {
  const { metric, range, reading, available, selection } = plot;
  const { timeZone } = useDateTime();
  const chartID = useId();
  const [width, setWidth] = useState(0);
  const { active, time, cursorX, hostPoint, overlayPoint, events, announcement } = useStatisticsCursor({ ...plot, width });
  const { title } = metricLabels[metric];

  return (
    <div className="statistics-plot" role="img" aria-label={`${title} over ${range}; ${available ? reading : "no data"}`}
      aria-describedby={chartID} tabIndex={0} {...events}>
      <StatisticsLines plot={plot} time={time} hostPoint={hostPoint} overlayPoint={overlayPoint} width={width} onResize={setWidth} />
      <span className="statistics-visually-hidden" id={chartID}>Use Left and Right arrow keys to inspect time. Home and End move to the start and end.</span>
      {!available && <p className="statistics-plot-empty">No metrics available</p>}
      {active && time !== null && available && (
        <StatisticsReadout time={time} cursorX={cursorX} width={width} title={title}
          hostReading={hostPoint?.reading} selectedReading={overlayPoint?.reading} selection={selection} />
      )}
      <div className="statistics-visually-hidden" aria-live="polite">{announcement}</div>
      {timeZone && plot.variant !== "sandbox" && <div className="statistics-zone">{timeZone}</div>}
    </div>
  );
}

function StatisticsLines({ plot, time, hostPoint, overlayPoint, width, onResize }: {
  plot: ChartProps;
  time: number | null;
  hostPoint?: PlotPoint;
  overlayPoint?: PlotPoint;
  width: number;
  onResize(width: number): void;
}) {
  const { metric, window: [from, to], range, host, overlay, capacity, selection } = plot;
  const { left, right, top, bottom } = statisticsPlotInsets;
  const { formatDateTime } = useDateTime();
  const divisions = width < 330 ? 3 : 4;
  const ticks = Array.from({ length: divisions + 1 }, (_, index) => from + (to - from) * index / divisions);
  const hostLine = useMemo(() => withGaps(host.points, host.step), [host.points, host.step]);
  const overlayLine = useMemo(() => withGaps(overlay.points, overlay.step), [overlay.points, overlay.step]);
  const hostColor = "var(--statistics-metric-color)";
  const overlayColor = "var(--statistics-selection-color)";
  const capacityLabel = (value: number) => `${formatNumber(value)}${metric === "cpu" && plot.variant !== "sandbox" ? "%"
    : value === gridMaximum ? metric === "cpu" ? " vCPU" : " GiB" : ""}`;
  const longRange = range === "7d" || range === "30d";
  const tickLabel = (value: number) => {
    if (!longRange) return formatDateTime(value, { style: "axis" });
    const date = formatDateTime(value, { style: "date" }).split(" ", 1)[0];
    return date === "—" ? date : date.slice(5);
  };
  // Recharts needs a domain and ticks for the grid even when there are no labels.
  const gridMaximum = capacity ?? 1;

  return (
    <div className="statistics-chart" aria-hidden="true">
      <ResponsiveContainer width="100%" height="100%" onResize={onResize}>
        <LineChart margin={{ top, right, bottom: 0, left: 0 }} accessibilityLayer={false}>
          <CartesianGrid
            stroke="var(--statistics-border)" vertical={false}
            horizontalValues={[0, gridMaximum / 4, gridMaximum / 2, gridMaximum * 3 / 4, gridMaximum]}
          />
          <XAxis
            type="number" scale="linear" dataKey="time" domain={[from, to]} allowDataOverflow
            height={bottom} ticks={ticks} interval={0} axisLine={false} tickLine={false}
            tick={props => (
              <text
                x={props.x} y={Number(props.y) + 13} fill="var(--color-muted)" fontSize={11} fontFamily="system-ui, sans-serif"
                textAnchor={props.index === 0 ? "start" : props.index === divisions ? "end" : "middle"}
              >
                {tickLabel(props.payload.value)}
              </text>
            )}
          />
          <YAxis
            domain={[0, gridMaximum]} allowDataOverflow width={left} ticks={[0, gridMaximum / 2, gridMaximum]}
            interval={0} axisLine={false} tickLine={false} tickMargin={6}
            tick={props => capacity === undefined ? null : (
              <text className="recharts-cartesian-axis-tick-value" x={props.x} y={props.y} fill="var(--statistics-muted)" fontSize={11}
                fontFamily="system-ui, sans-serif" textAnchor="end" dominantBaseline="central">
                {capacityLabel(props.payload.value)}
              </text>
            )}
          />
          <Line data={hostLine} dataKey="value" stroke={hostColor} strokeWidth={1.8} dot={hostLine.length === 1} activeDot={false} isAnimationActive={false} />
          {selection && <Line data={overlayLine} dataKey="value" stroke={overlayColor} strokeWidth={1.8} dot={overlayLine.length === 1} activeDot={false} isAnimationActive={false} />}
          {time !== null && <ReferenceLine x={time} stroke="var(--color-control-hover)" />}
          {hostPoint?.value != null && <ReferenceDot x={hostPoint.time} y={hostPoint.value} r={3.5} fill={hostColor} stroke="none" />}
          {selection && overlayPoint?.value != null && <ReferenceDot x={overlayPoint.time} y={overlayPoint.value} r={3.5} fill={overlayColor} stroke="none" />}
        </LineChart>
      </ResponsiveContainer>
    </div>
  );
}
