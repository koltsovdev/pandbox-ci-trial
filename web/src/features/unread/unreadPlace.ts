import type { FeedPost } from "../conversationHistory/projectFeed";
import type { HistoryEvent } from "../conversationHistory/types";

/** The space above a message the chat opened at. */
export const placeInset = 12;

/** What the server counts as a message: a text or a file of the primary agent. */
export function countsAsUnread({ type, role, data }: HistoryEvent) {
  return role === "primary" && (type === "agent.file.export" ||
    type === "agent.text" && typeof data?.text === "string" && data.text.trim() !== "");
}

/** The messages a row shows, oldest first. The calls and thoughts beside them are not messages. */
export function messagesIn(row: FeedPost): number[] {
  if (row.local) return [];
  return [...(row.hideBody ? [] : [row.event]), ...row.replies.map(reply => reply.event)]
    .filter(countsAsUnread).map(event => event.seq);
}

type Entry = { key: string; row?: FeedPost };
export type Place = { index: number; seq: number };

/** The first message of the feed at `from` or after it. */
export function messageFrom(entries: readonly Entry[], from: number): Place | undefined {
  for (const [index, { row }] of entries.entries()) {
    const seq = row && messagesIn(row).find(seq => seq >= from);
    if (seq !== undefined) return { index, seq };
  }
}

/** The first unread message below the screen. Never one above it: the button only leads down. */
export function unreadBelow(entries: readonly Entry[], read: number, rows: readonly { start: number; end: number }[],
  screen: { top: number; bottom: number }): Place | undefined {
  for (const [index, { row }] of entries.entries()) {
    const box = rows[index];
    if (!row || !box || box.end <= screen.bottom || box.start - placeInset <= screen.top + 1) continue;
    const seq = messagesIn(row).find(seq => seq > read);
    if (seq !== undefined) return { index, seq };
  }
}

/** What brings the message at `from` to the top of the screen: another page, or the place itself.
 * Calls fold into one row, so a whole page can be lower than the screen. */
export function stepTo({ entries, from, start, height, total, newer, older, loading }: {
  entries: readonly Entry[]; from?: number; start: (index: number) => number; height: number; total: number;
  /** Pages that can still be read, and no request for them has failed. */
  newer: boolean; older: boolean; loading: boolean;
}): { place?: Place; next: "newer" | "older" | "wait" | "done" } {
  const place = from === undefined ? undefined : messageFrom(entries, from);
  const next = from === undefined ? "done"
    : !place ? newer ? "newer" : "done"
    : older && start(place.index) < placeInset ? "older"
    : newer && total - start(place.index) + placeInset < height ? "newer" : "done";
  return { place, next: next !== "done" && loading ? "wait" : next };
}
