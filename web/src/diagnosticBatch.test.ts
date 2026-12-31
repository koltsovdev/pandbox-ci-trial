import { expect, it } from "vitest";
import { admit, appendFeedOpens, appendPerformance, assembleBatch, withinBudget } from "./diagnosticBatch";

// The stats record closing a batch can be large. Records that fit the
// 15,500-byte budget plus the stats must still fit the server's 16,384-byte
// limit: feed history gives way, and the connection events are kept.
it("reserves the stats record before choosing the batch records", () => {
  const size = (events: object[]) => new TextEncoder().encode(JSON.stringify({ events })).byteLength;
  const traffic = Object.fromEntries(Array.from({ length: 33 }, (_, index) => [`counter_${index}`, Number.MAX_SAFE_INTEGER]));
  const browser = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa";
  const history = { event: "history_settled", browser_id: browser, sandbox_id: "1234567890abcdef12345678",
    conversation_id: "abcdef1234567890abcdef12", history_pages: 3, history_posts: 120, history_before: 4000,
    history_floor: 0, history_older: true, history_fills: true, history_button: false,
    history_first_continuation: false, history_reason: "away_from_top", visibility: "visible" };
  const received = { event: "workspace_received", cursor: "c".repeat(7000) };
  const state = { event: "workspace_state", cursor: "" };
  state.cursor = "c".repeat(15500 - size([received, history, state]));
  // Without the reserve the history would fit and the request would not.
  expect(withinBudget([received, history, state], 15500)).toContain(history);
  const without = assembleBatch([received, state], 2, traffic, browser);
  const withHistory = assembleBatch([received, history, state], 2, traffic, browser);
  for (const batch of [without, withHistory]) {
    expect(size(batch)).toBeLessThanOrEqual(16384);
    expect(batch.slice(0, -1)).toEqual([received, state]);
  }
  expect(without.at(-1)).toEqual({ event: "browser_traffic_stats", browser_id: browser,
    traffic: { ...traffic, diagnostics_sent: 2, diagnostics_dropped: 2 } });
  expect(withHistory.at(-1)).toMatchObject({ traffic: { diagnostics_sent: 2, diagnostics_dropped: 3 } });
});

// A full queue: feed history gives up its slot to any event and never takes
// one; a critical event displaces the oldest other record; the rest are refused.
it("admits records into a full queue by priority without changing the given queue", () => {
  const states = Array.from({ length: 19 }, (_, index) => ({ event: "workspace_state", index }));
  const history = { event: "history_settled", conversation_id: "abcdef1234567890abcdef12" };
  const action = { event: "action_request" };
  expect(admit(states, action)).toEqual({ queue: [...states.slice(1), action], outcome: "displaced" });
  expect(admit(states, { event: "workspace_state" })).toEqual({ queue: states, outcome: "refused" });
  expect(admit(states, history)).toEqual({ queue: states, outcome: "refused" });
  const withHistory = [...states.slice(0, 5), history, ...states.slice(6)];
  const state = { event: "workspace_state" };
  expect(admit(withHistory, state)).toEqual({ queue: [...states.slice(0, 5), ...states.slice(6), state], outcome: "displaced" });
  const latest = { ...history, history_posts: 4 };
  expect(admit(withHistory, latest)).toEqual({ queue: [...states.slice(0, 5), latest, ...states.slice(6)], outcome: "replaced" });
  const actions = states.map(() => action);
  expect(admit(actions, { event: "action_result" })).toEqual({ queue: actions, outcome: "refused" });
  expect(states).toHaveLength(19);
  expect(withHistory[5]).toBe(history);
});

// Feed opening samples only take the room a batch leaves: the events chosen
// for the batch stay the same, and what does not fit waits.
it("adds feed opening samples to the stats record only in the remaining room", () => {
  const size = (events: object[]) => new TextEncoder().encode(JSON.stringify({ events })).byteLength;
  const sample = { entry: "sidebar", outcome: "shown", elapsed_ms: 912, conversation_ms: 80, history_request_ms: 81, history_ms: 640 } as const;
  const samples = Array.from({ length: 10 }, () => sample);
  const stats = { event: "browser_traffic_stats", browser_id: "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa", traffic: {} };
  const room = (free: number) => {
    const state = { event: "workspace_state", cursor: "" };
    state.cursor = "c".repeat(16384 - free - size([state, stats]));
    return [state, stats];
  };
  const events = room(2000);
  const full = appendFeedOpens(events, samples, 10, 2);
  expect(full.events[0]).toBe(events[0]);
  expect(events[1]).toBe(stats);
  expect(full).toMatchObject({ sent: 8, counted: true });
  expect(full.events[1]).toEqual({ ...stats, feed_opens_completed: 10, feed_opens_dropped: 2, feed_opens: samples.slice(0, 8) });
  const some = appendFeedOpens(room(400), samples, 10, 2);
  expect(some.sent).toBeGreaterThan(0);
  expect(some.sent).toBeLessThan(8);
  const counts = appendFeedOpens(room(60), samples, 10, 2);
  expect(counts).toMatchObject({ sent: 0, counted: true });
  const none = room(10);
  expect(appendFeedOpens(none, samples, 10, 2)).toEqual({ events: none, sent: 0, counted: false });
  for (const batch of [full, some, counts]) expect(size(batch.events)).toBeLessThanOrEqual(16384);
  expect(appendFeedOpens(room(2000), [], 0, 0)).toMatchObject({ sent: 0, counted: false });
});

it("fits performance into the remaining bytes after feed samples and reports every omission", () => {
  const samples = Array.from({ length: 96 }, () => ({ group: "sessions", outcome: "2xx", total_ms: 42 }));
  for (const available of [0, 20, 100, 650, 9000]) {
    const bytes = (events: object[]) => new TextEncoder().encode(JSON.stringify({ events })).byteLength;
    const stats = { event: "browser_traffic_stats", feed_opens: [{ entry: "reload", elapsed_ms: 31 }] };
    const front = { text: "ø".repeat(200) };
    front.text += "a".repeat(16384 - available - bytes([front, stats]));
    const events: Record<string, unknown>[] = [front, { ...stats }];
    const carry = appendPerformance(events, { samples, dropped: 2 });
    expect(bytes(events)).toBeLessThanOrEqual(16384);
    expect(events[1]).toMatchObject(stats);
    const sent = (events[1].performance as unknown[] | undefined)?.length ?? 0;
    expect(sent + Number(events[1].performance_dropped ?? 0) + carry).toBe(98);
    if (available >= 9000) expect(sent).toBe(96);
  }
});
