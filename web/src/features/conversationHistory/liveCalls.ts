import { textField, toolDetails } from "./rows";
import type { FeedPost } from "./projectFeed";

/** A call in the line of the work. Without an end it is still running. */
export type LiveCall = { key: string; start: number; end?: number; receivedAt?: number };

/** What the line says: a call, or without one that the agent thinks. */
export type ShownCall = {
  call?: string;
  /** When the words changed. */
  at: number;
  /** When the words may change without a new event. */
  wake?: number;
};

// A call stays for a second after its end, and words change no sooner than this.
const afterEnd = 1000;
const betweenWords = 600;

export function nextShown(previous: ShownCall | undefined, calls: readonly LiveCall[], now: number): ShownCall {
  let running: LiveCall | undefined;
  let last: LiveCall | undefined;
  for (const call of calls) {
    if (call.end === undefined) {
      if (!running || call.start >= running.start) running = call;
    } else if (!last || call.end >= last.end!) last = call;
  }
  const until = last?.receivedAt === undefined ? undefined : last.receivedAt + afterEnd;
  const held = !running && until !== undefined && now < until;
  const call = running?.key ?? (held ? last?.key : undefined);
  if (previous && previous.call !== call && now < previous.at + betweenWords &&
      (previous.call === undefined || calls.some(({ key }) => key === previous.call))) {
    return { call: previous.call, at: previous.at, wake: previous.at + betweenWords };
  }
  return { call, at: previous && previous.call === call ? previous.at : now, wake: held ? until : undefined };
}

function time(value: string | undefined) {
  const parsed = value === undefined ? NaN : Date.parse(value);
  return Number.isFinite(parsed) ? parsed : undefined;
}

/** When a call started and ended, as far as the history tells. */
export function callTimes(row: FeedPost) {
  const { data } = toolDetails(row);
  const completed = [row.event, ...row.updates].find(event => event.data?.phase === "completed");
  return {
    start: time(textField(data, "started_at")) ?? (row.event.data?.phase === "started" ? time(row.event.at) : undefined),
    end: completed && (time(textField(completed.data, "completed_at")) ?? time(completed.at)),
  };
}

export function liveCall(row: FeedPost): LiveCall {
  const { start = 0, end } = callTimes(row);
  // A call that will have no outcome is over.
  return { key: row.key, start, end: end ?? (row.toolStatus === "ended" ? start : undefined), receivedAt: row.receivedAt };
}

export function clockTime(seconds: number) {
  return `${Math.floor(seconds / 60)}:${String(seconds % 60).padStart(2, "0")}`;
}

/** From the start of the first call to the end of the last. Nothing when one of them is not known. */
export function callsDuration(row: Pick<FeedPost, "tools" | "continuation">) {
  // The earlier calls of a continuation are not loaded.
  if (row.continuation || !row.tools.length) return;
  let first = Infinity, last = -Infinity;
  for (const tool of row.tools) {
    const { start, end } = callTimes(tool);
    if (start === undefined || end === undefined) return;
    first = Math.min(first, start);
    last = Math.max(last, end);
  }
  const seconds = Math.max(1, Math.round((last - first) / 1000));
  return seconds < 60 ? `${seconds} s` : clockTime(seconds);
}
