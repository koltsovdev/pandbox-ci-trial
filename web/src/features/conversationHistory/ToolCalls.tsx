import { useEffect, useLayoutEffect, useMemo, useRef, useState, type ReactNode } from "react";
import { ActivityBlocks } from "../../AgentStatus";
import { Disclosure, DisclosureIndicator } from "../../ui/Disclosure";
import { callFailed, callWords } from "./callWords";
import type { Expansion } from "./HistoryCard";
import { callsDuration, callTimes, clockTime, liveCall, nextShown, type LiveCall } from "./liveCalls";
import type { FeedPost } from "./projectFeed";

/** Seconds since a moment. Only this text changes with them. */
export function Clock({ since, showZero = true, prefix = "" }: { since: number; showZero?: boolean; prefix?: string }) {
  const [now, setNow] = useState(Date.now);
  const elapsed = Math.max(0, now - since);
  useEffect(() => {
    if (!Number.isFinite(since)) return;
    let timer: number;
    const tick = () => {
      const time = Date.now();
      setNow(time);
      timer = window.setTimeout(tick, 1000 - Math.max(0, time - since) % 1000);
    };
    tick();
    return () => window.clearTimeout(timer);
  }, [since]);
  const seconds = Math.floor(elapsed / 1000);
  return Number.isFinite(seconds) && (showZero || seconds > 0) ? prefix + clockTime(seconds) : null;
}

function useShownCall(calls: readonly LiveCall[]) {
  const [shown, setShown] = useState(() => nextShown(undefined, calls, Date.now()));
  const latest = useRef(shown);
  useLayoutEffect(() => {
    let timer: number | undefined;
    const update = () => {
      latest.current = nextShown(latest.current, calls, Date.now());
      setShown(latest.current);
      const { wake } = latest.current;
      if (wake !== undefined) timer = window.setTimeout(update, Math.max(1, wake - Date.now()));
    };
    update();
    return () => window.clearTimeout(timer);
  }, [calls]);
  return shown.call;
}

/** While the work goes on its bubble only grows, so that the right edge does not jump with the words. */
export function growBubble(bubble: HTMLDivElement | null) {
  if (!bubble || typeof ResizeObserver === "undefined") return;
  let widest = 0;
  const observer = new ResizeObserver(() => {
    const { width } = bubble.getBoundingClientRect();
    if (width <= widest) return;
    widest = width;
    bubble.style.minWidth = `min(100%, ${width}px)`;
  });
  observer.observe(bubble, { box: "border-box" });
  return () => {
    observer.disconnect();
    bubble.style.minWidth = "";
  };
}

// Measure what would fit in a full-width bubble, even when the current name is short.
function fitFailures(line: HTMLSpanElement | null) {
  const body = line?.closest(".history-post-body");
  const summary = line?.parentElement;
  if (!line || !body || !summary || typeof ResizeObserver === "undefined") return;
  const fixed = Array.from(line.children).filter(item => !item.classList.contains("history-live-name"));
  const measure = () => {
    const area = body.getBoundingClientRect();
    const inset = line.getBoundingClientRect().left - area.left;
    let room = area.width - 2 * inset - parseFloat(getComputedStyle(summary).paddingInlineEnd);
    for (const item of fixed) {
      const style = getComputedStyle(item);
      room -= item.getBoundingClientRect().width + parseFloat(style.marginInlineStart) + parseFloat(style.marginInlineEnd);
    }
    line.toggleAttribute("data-compact", room < 90);
  };
  measure();
  const observer = new ResizeObserver(measure);
  for (const item of [body, ...fixed]) observer.observe(item);
  return () => {
    observer.disconnect();
    line.removeAttribute("data-compact");
  };
}

/** One line for the work that goes on: how many calls, which one now, for how long. */
export function LiveLine({ row, live }: { row: FeedPost; live: NonNullable<FeedPost["live"]> }) {
  const calls = useMemo(() => row.tools.map(liveCall), [row.tools]);
  const key = useShownCall(calls);
  const count = row.tools.length;
  const failed = row.tools.filter(callFailed).length;
  const shown = live.lost ? undefined : row.tools.find(tool => tool.key === key);
  const words = shown && callWords(shown);
  const time = shown && liveCall(shown);
  const ended = time?.end === undefined ? 0 : Math.floor((time.end - time.start) / 1000);
  return <span className="history-live" data-lost={live.lost || undefined} ref={failed ? fitFailures : undefined}>
    <ActivityBlocks kind="working" />
    {count > 0 && <>
      <span className="history-live-count">{count} {count === 1 ? "call" : "calls"}</span>
      {failed > 0 && <span className="history-live-failed">, {failed} failed</span>}
      <span className="history-live-dot">·</span>
    </>}
    {words ? words.code ? <code className="history-live-name">{words.text}</code> : <span className="history-live-name">{words.text}</span>
      : <span className="history-live-name history-live-state">{live.lost ? "Reconnecting" : "Thinking"}</span>}
    <span className="history-live-time">
      {live.lost ? null : !time ? <Clock key="thinking" since={live.since} />
        : time.end === undefined ? <Clock key={key} since={time.start} showZero={false} />
        : ended > 0 && clockTime(ended)}
    </span>
  </span>;
}

function Summary({ row, open }: { row: FeedPost; open: boolean }) {
  const { live } = row;
  const failed = row.tools.filter(callFailed).length;
  const duration = live ? undefined : callsDuration(row);
  // In the open list the running call shows its own time.
  const paused = live && open && (live.lost || row.tools.every(tool => tool.toolStatus === "ended" || callTimes(tool).end !== undefined));
  return <span>
    <span>Tool calls · {row.tools.length}</span>
    <span className="history-calls-rest">
      {!live && failed > 0 && ` · ${failed} failed`}{duration && ` · ${duration}`}
      {paused && (live.lost ? " · Reconnecting" : <> · Thinking <Clock since={live.since} /></>)}
    </span>
  </span>;
}

export function ToolCalls({ row, expansion, children }: { row: FeedPost; expansion: Expansion; children: ReactNode }) {
  const id = `${row.key}/tools`;
  const open = expansion.expandedSections.has(id);
  return <Disclosure className="history-details" open={open}
    onToggle={event => expansion.setOpen(id, event.currentTarget.open)}
    summary={<summary>{row.live && !open ? <LiveLine row={row} live={row.live} />
      : <DisclosureIndicator><Summary row={row} open={open} /></DisclosureIndicator>}</summary>}>
    {open && children}
  </Disclosure>;
}
