import { useEffect, useLayoutEffect, useRef, type RefObject } from "react";
import { feedOpenEpoch, reportFeedOpen } from "../../connectionDiagnostics";
import type { Session } from "../../api";
import type { FeedOpenSample } from "../../diagnosticBatch";
import type { WorkspaceRoute } from "../../workspaceNavigation";

// How long one opening of a conversation feed takes, from navigation to
// the last saved post shown above the composer. Off unless Manager enables it.
type Stage = "conversation_ms" | "history_request_ms" | "history_ms";
type Attempt = {
  entry: FeedOpenSample["entry"];
  sandbox: string;
  start: number;
  epoch: number;
  conversation?: string;
  stages: Partial<Record<Stage, number>>;
  last: number;
  claims: number;
  timer: number;
  release?: number;
};

const timeoutMs = 60_000;
let attempt: Attempt | undefined;

// Each attempt ends once. Its stages and its end never go back in time.
function finish(target: Attempt, outcome: FeedOpenSample["outcome"], at = performance.now()) {
  if (attempt !== target) return;
  attempt = undefined;
  window.clearTimeout(target.timer);
  window.clearTimeout(target.release);
  document.removeEventListener("visibilitychange", hide);
  const ms = (value: number) => Math.round(value - target.start);
  const sample: FeedOpenSample = { entry: target.entry, outcome, elapsed_ms: ms(Math.max(at, target.last)) };
  for (const [stage, value] of Object.entries(target.stages) as [Stage, number][]) sample[stage] = ms(value);
  reportFeedOpen(sample, target.epoch);
}

function hide() {
  if (attempt && document.visibilityState === "hidden") finish(attempt, "hidden");
}

// Only a click that opens a headless conversation view anew is measured: not
// the view already shown, and not an incompatible sandbox, which shows its
// retained view instead of a feed.
export function opensFeed(item: Pick<Session, "id" | "launch_mode" | "incompatibility">, opened: WorkspaceRoute) {
  return item.launch_mode === "headless" && !item.incompatibility &&
    !(opened.kind === "sandbox" && opened.sandboxId === item.id && opened.historyId === undefined);
}

// A fresh document starts at navigation, including the time spent loading
// the app. A long sign-in or an idle tab is outside the measurement window.
export function startInitialFeed(sandbox: string, from: "home" | "direct") {
  if (feedOpenEpoch() === undefined || performance.now() >= timeoutMs) return;
  const nav = performance.getEntriesByType?.("navigation")[0] as PerformanceNavigationTiming | undefined;
  startFeedOpen(sandbox, 0, nav?.type === "reload" ? "reload" : from);
}

// A new attempt interrupts the previous one, so A→B→A never mixes two feeds.
export function startFeedOpen(sandbox: string, start: number, entry: FeedOpenSample["entry"] = "sidebar") {
  if (attempt) finish(attempt, "interrupted", start);
  const epoch = feedOpenEpoch();
  if (epoch === undefined || document.visibilityState === "hidden") return;
  const next: Attempt = { entry, sandbox, start, epoch, stages: {}, last: start, claims: 0, timer: 0 };
  next.timer = window.setTimeout(() => finish(next, "timeout"), timeoutMs);
  document.addEventListener("visibilitychange", hide);
  attempt = next;
}

// Access checks such as an MFA prompt hide the workspace: the attempt ends.
export function interruptFeedOpen() {
  if (attempt) finish(attempt, "interrupted");
}

function mark(target: Attempt, stage: Stage) {
  if (target.stages[stage] !== undefined) return;
  target.last = Math.max(performance.now(), target.last);
  target.stages[stage] = target.last;
}

// The sandbox view holds its attempt while mounted. Leaving it interrupts the
// attempt after the current task, so a Strict Mode remount keeps it.
export function useFeedOpenAttempt(sandbox: string, measured: boolean, conversationID?: string, empty?: boolean, initial = false) {
  const started = useRef(false);
  useLayoutEffect(() => {
    if (initial && measured && !started.current) {
      started.current = true;
      startInitialFeed(sandbox, "direct");
    }
    const current = attempt;
    if (!measured || current?.sandbox !== sandbox) return;
    current.claims++;
    window.clearTimeout(current.release);
    return () => {
      if (--current.claims === 0) current.release = window.setTimeout(() => finish(current, "interrupted"), 0);
    };
  }, [sandbox, measured, initial]);
  useLayoutEffect(() => {
    const current = attempt;
    if (!measured || current?.sandbox !== sandbox) return;
    if (conversationID && current.conversation === undefined) {
      current.conversation = conversationID;
      mark(current, "conversation_ms");
    } else if (empty && current.conversation === undefined) finish(current, "empty");
  }, [sandbox, measured, conversationID, empty]);
}

export function markFeedHistory(conversationID: string, stage: "history_request_ms" | "history_ms") {
  if (attempt?.conversation === conversationID) mark(attempt, stage);
}

export function failFeedHistory(conversationID: string) {
  if (attempt?.conversation === conversationID) finish(attempt, "error");
}

// The seq of the last saved post. Pending sends only follow it, so the scan
// from the end visits them and one saved row.
export function lastSavedSeq(rows: readonly { seq: number; local?: unknown }[]) {
  for (let index = rows.length - 1; index >= 0; index--) if (!rows[index].local) return rows[index].seq;
  return undefined;
}

// The bottom edge of the row is inside the feed and above the composer. Of a
// message the feed opened at, which can be longer than the screen, the top edge is.
function shown(viewport: HTMLElement, row: Element, inset: number, top: boolean) {
  if (!row.isConnected || !viewport.contains(row)) return false;
  const area = viewport.getBoundingClientRect();
  const rect = row.getBoundingClientRect();
  if (top) return rect.height > 0 && rect.top >= area.top - 1 && rect.top < area.bottom - inset;
  return rect.height > 0 && rect.bottom > area.top && rect.bottom <= area.bottom - inset + 1;
}

// Waits for the last saved post of the current projection: two animation
// frames in a row must find the same row shown in a visible document. An
// empty projection counts only once no automatic page can add rows.
export function useFeedOpenShown(conversationID: string, viewport: RefObject<HTMLElement | null>,
  seq: number | undefined, inset: number, loaded: boolean, settledEmpty: boolean, top = false) {
  useEffect(() => {
    const current = attempt;
    if (!loaded || !current || current.conversation !== conversationID) return;
    if (seq === undefined) {
      if (settledEmpty) finish(current, "empty");
      return;
    }
    let frame = 0;
    let seen: { row: Element; at: number } | undefined;
    const check = () => {
      if (attempt !== current) return;
      const element = viewport.current;
      const row = element?.querySelector(`li[data-seq="${seq}"]`);
      if (element && row && document.visibilityState === "visible" && shown(element, row, inset, top)) {
        if (seen?.row === row) {
          finish(current, "shown", seen.at);
          return;
        }
        seen = { row, at: performance.now() };
      } else seen = undefined;
      frame = requestAnimationFrame(check);
    };
    frame = requestAnimationFrame(check);
    return () => cancelAnimationFrame(frame);
  }, [conversationID, viewport, seq, inset, loaded, settledEmpty, top]);
}
