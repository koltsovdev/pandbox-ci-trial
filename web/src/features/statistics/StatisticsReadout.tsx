import { useLayoutEffect, useRef } from "react";
import { DateTime } from "../../ui/DateTime";
import { TooltipSurface } from "../../ui/Tooltip";

const readoutCursorGap = 8;
const readoutEdgeInset = 4;

export function StatisticsReadout({ time, cursorX, width, title, hostReading, selectedReading, selection }: {
  time: number;
  cursorX: number;
  width: number;
  title: string;
  hostReading?: string;
  selectedReading?: string;
  selection?: string;
}) {
  const ref = useRef<HTMLDivElement>(null);
  useLayoutEffect(() => {
    const readout = ref.current;
    if (!readout || width === 0) return;
    readout.style.left = `${readoutPosition(cursorX, width, readout.offsetWidth)}px`;
  });

  return (
    <TooltipSurface ref={ref} className="statistics-chart-readout" aria-hidden="true" data-cursor-time={Math.round(time)}>
      <strong><DateTime value={time} seconds={false} /></strong>
      <div>{hostReading !== undefined ? `${title} · ${hostReading}` : "No sample"}</div>
      {selection && <div className="statistics-tooltip-selection">{selection} · {selectedReading ?? "Not measured"}</div>}
    </TooltipSurface>
  );
}

function readoutPosition(cursorX: number, width: number, readoutWidth: number) {
  const preferred = cursorX < width / 2 ? cursorX + readoutCursorGap : cursorX - readoutWidth - readoutCursorGap;
  return Math.max(readoutEdgeInset, Math.min(preferred, width - readoutWidth - readoutEdgeInset));
}
