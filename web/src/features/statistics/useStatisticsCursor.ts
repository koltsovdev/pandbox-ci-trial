import type { KeyboardEvent, PointerEvent } from "react";
import { useDateTime } from "../../ui/DateTime";
import type { Metric } from "./StatisticsChart";
import { readingAt, type PlotPoint } from "./series";

export const statisticsPlotInsets = { left: 68, right: 12, top: 11, bottom: 26 };

export type PlotTrace = {
  points: PlotPoint[];
  step: number;
  lastGoodAt?: string;
  state?: "live" | "stale" | "unavailable";
};

export type StatisticsCursor = { metric: Metric; time: number; keyboard?: boolean };

export function useStatisticsCursor({ metric, window, width, host, overlay, selection, cursor, onCursorChange, available }: {
  metric: Metric;
  window: [number, number];
  width: number;
  host: PlotTrace;
  overlay: PlotTrace;
  selection?: string;
  cursor: StatisticsCursor | null;
  onCursorChange(cursor: StatisticsCursor | null): void;
  available: boolean;
}) {
  const { formatDateTime } = useDateTime();
  const [from, to] = window;
  const { left, right } = statisticsPlotInsets;
  const plotWidth = Math.max(0, width - left - right);
  const active = cursor?.metric === metric;
  const time = active ? Math.min(to, Math.max(from, cursor.time)) : null;
  const cursorX = time === null ? 0 : left + (time - from) / (to - from) * plotWidth;
  const hostPoint = active && time !== null ? readingAt(host.points, time, host.step) : undefined;
  const overlayPoint = active && time !== null ? readingAt(overlay.points, time, overlay.step) : undefined;
  const announcement = active && cursor.keyboard && time !== null
    ? [formatDateTime(time, { seconds: false }), hostPoint?.reading ?? "No sample",
      selection && [selection, overlayPoint?.reading ?? "Not measured"].join(" · ")].filter(Boolean).join(". ")
    : "";

  function movePointer(event: PointerEvent<HTMLDivElement>) {
    if (!available || plotWidth === 0) return;
    const fraction = (event.clientX - event.currentTarget.getBoundingClientRect().left - left) / plotWidth;
    onCursorChange({ metric, time: from + Math.min(1, Math.max(0, fraction)) * (to - from) });
  }

  function handleKey(event: KeyboardEvent<HTMLDivElement>) {
    if (!available || !["ArrowLeft", "ArrowRight", "Home", "End"].includes(event.key)) return;
    event.preventDefault();
    onCursorChange({ metric, time: keyboardCursorTime(event.key, window, active ? time ?? to : to, host.step), keyboard: true });
  }

  function clear() {
    if (active) onCursorChange(null);
  }

  return {
    active, time, cursorX, hostPoint, overlayPoint, announcement,
    events: {
      onPointerMove: movePointer, onPointerDown: movePointer,
      onPointerLeave: (event: PointerEvent<HTMLDivElement>) => { if (event.pointerType !== "touch") clear(); },
      onPointerCancel: clear,
      onKeyDown: handleKey,
      onFocus: (event: React.FocusEvent<HTMLDivElement>) => {
        if (available && event.currentTarget.matches(":focus-visible")) onCursorChange({ metric, time: to, keyboard: true });
      },
      onBlur: clear,
    },
  };
}

function keyboardCursorTime(key: string, [from, to]: [number, number], current: number, step: number) {
  if (key === "Home") return from;
  if (key === "End") return to;
  return Math.min(to, Math.max(from, current + (key === "ArrowLeft" ? -step : step)));
}
