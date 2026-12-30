export type Diagnostic = Record<string, unknown>;

const encoder = new TextEncoder();
const queueSlots = 19;
const batchBytes = 15500;
// The server rejects a larger request body, and with it the whole batch.
const requestBytes = 16384;
// Events that may displace another record from a full queue.
const critical = new Set([
  "auth_transition",
  "action_request",
  "action_result",
  "creation_accepted",
  "connection_check",
  "integration_ignored",
]);

const isHistory = (entry: Diagnostic) => entry.event === "history_settled";

// admit returns the queue after one more record arrives, leaving the given
// queue unchanged. Feed history replaces the queued record of its
// conversation. Feed history is the least urgent record: in a full queue it
// never displaces another event and gives up its slot first. Otherwise a
// critical event displaces the oldest other one and the rest are refused.
// The caller counts a displaced or refused record as dropped.
export function admit(
  queue: readonly Diagnostic[],
  item: Diagnostic,
): {
  queue: readonly Diagnostic[];
  outcome: "added" | "replaced" | "displaced" | "refused";
} {
  const queued = isHistory(item)
    ? queue.findIndex(
        (entry) =>
          isHistory(entry) && entry.conversation_id === item.conversation_id,
      )
    : -1;
  if (queued >= 0)
    return {
      queue: queue.map((entry, index) => (index === queued ? item : entry)),
      outcome: "replaced",
    };
  if (queue.length < queueSlots)
    return { queue: [...queue, item], outcome: "added" };
  let evicted = isHistory(item) ? -1 : queue.findIndex(isHistory);
  if (evicted < 0 && critical.has(String(item.event)))
    evicted = queue.findIndex((entry) => !critical.has(String(entry.event)));
  if (evicted < 0) return { queue, outcome: "refused" };
  return {
    queue: [...queue.slice(0, evicted), ...queue.slice(evicted + 1), item],
    outcome: "displaced",
  };
}

// withinBudget returns the records whose batch fits in limit bytes, in the
// order they were accepted. Every other event claims the budget first, in
// order, then feed history uses what is left. A record that does not fit is
// left out and later, smaller ones still go.
export function withinBudget(
  pending: readonly Diagnostic[],
  limit: number,
): Diagnostic[] {
  const kept = new Set<Diagnostic>();
  for (const history of [false, true])
    for (const item of pending)
      if (
        isHistory(item) === history &&
        encoder.encode(JSON.stringify({ events: [...kept, item] }))
          .byteLength <= limit
      )
        kept.add(item);
  return pending.filter((item) => kept.has(item));
}

// assembleBatch returns the events of one request: the records that fit,
// then the stats record. The stats record's largest size and the comma
// before it are reserved first, so the request body stays within
// requestBytes. That size counts a full queue as both sent and dropped, so
// the reserve does not depend on how many records are pending.
export function assembleBatch(
  pending: readonly Diagnostic[],
  dropped: number,
  traffic: Record<string, number>,
  browserID: string,
): Diagnostic[] {
  const stats = (sent: number, lost: number) => ({
    event: "browser_traffic_stats",
    browser_id: browserID,
    traffic: { ...traffic, diagnostics_sent: sent, diagnostics_dropped: lost },
  });
  const largest = stats(queueSlots, dropped + queueSlots);
  const reserved = 1 + encoder.encode(JSON.stringify(largest)).byteLength;
  const events = withinBudget(
    pending,
    Math.min(batchBytes, requestBytes - reserved),
  );
  events.push(stats(events.length, dropped + pending.length - events.length));
  return events;
}

// The ways one opening ends: Go feedopen.Outcomes and OpenAPI BrowserFeedOpen.
export const feedOpenOutcomes = ["shown", "empty", "error", "hidden", "interrupted", "timeout"] as const;
// One finished opening of a conversation feed, in ms after its start.
export type FeedOpenSample = {
  entry: "sidebar" | "direct" | "reload" | "home" | "questions";
  outcome: (typeof feedOpenOutcomes)[number];
  elapsed_ms: number;
  conversation_ms?: number;
  history_request_ms?: number;
  history_ms?: number;
};
export const feedOpenSlots = 8;

// appendFeedOpens adds feed opening samples and their counts to the stats
// record closing a batch, only in the room the batch leaves under
// requestBytes: the other events stay exactly as chosen. sent is how many of
// the samples went in, counted whether the counts did.
export function appendFeedOpens(
  events: Diagnostic[],
  samples: readonly FeedOpenSample[],
  completed: number,
  dropped: number,
): { events: Diagnostic[]; sent: number; counted: boolean } {
  let result = { events, sent: 0, counted: false };
  if (!samples.length && !completed && !dropped) return result;
  const others = events.slice(0, -1);
  const fits = (stats: Diagnostic) =>
    encoder.encode(JSON.stringify({ events: [...others, stats] })).byteLength <=
    requestBytes;
  const counts = {
    ...events[events.length - 1],
    feed_opens_completed: completed,
    feed_opens_dropped: dropped,
  };
  if (!fits(counts)) return result;
  result = { events: [...others, counts], sent: 0, counted: true };
  for (let sent = 1; sent <= Math.min(samples.length, feedOpenSlots); sent++) {
    const stats = { ...counts, feed_opens: samples.slice(0, sent) };
    if (!fits(stats)) break;
    result = { events: [...others, stats], sent, counted: true };
  }
  return result;
}

// Feed openings and connection events keep their existing budget. Account for
// the samples that could not fit, including the counter's own encoded length.
export function appendPerformance(events: Diagnostic[], batch: { samples: readonly unknown[]; dropped: number }) {
  const { samples, dropped } = batch;
  if (!samples.length && !dropped) return 0;
  const stats = events[events.length - 1];
  const size = (value: unknown) => encoder.encode(JSON.stringify(value)).byteLength;
  const lost = dropped + samples.length;
  const available = requestBytes - size({ events }) - size({ performance_dropped: lost }) + 1;
  if (available < 0) return lost;
  let remaining = available - size({ performance: [] }) + 1;
  let sent = 0;
  for (const sample of samples) {
    remaining -= size(sample) + Number(sent > 0);
    if (remaining < 0) break;
    sent++;
  }
  if (sent) stats.performance = samples.slice(0, sent);
  stats.performance_dropped = lost - sent;
  return 0;
}
