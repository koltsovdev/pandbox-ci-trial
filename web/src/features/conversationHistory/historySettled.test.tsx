// @vitest-environment jsdom
import { act, cleanup, render, renderHook } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { clearConnectionDiagnostics, diagnoseConnection } from "../../connectionDiagnostics";
import { ConversationFeed } from "./ConversationFeed";
import { historyReason, historySettleDelayMs, useHistorySettledObservation, type HistoryPagination } from "./historySettled";
import type { HistoryEvent, HistoryPage } from "./types";
import { mergePage } from "./useConversationHistory";

const sandbox = "1234567890abcdef12345678";
const conversation = "abcdef1234567890abcdef12";
let requests: { events: Record<string, unknown>[] }[] = [];

// The real diagnostics module behind a recording wrapper, so a test can tell
// when the hook queues an observation apart from when the flush sends it.
vi.mock("../../connectionDiagnostics", async importOriginal => {
  const actual = await importOriginal<typeof import("../../connectionDiagnostics")>();
  return { ...actual, diagnoseConnection: vi.fn(actual.diagnoseConnection) };
});
const sent = () => requests.flatMap(body => body.events);

// Default fake timers also drive performance.now and animation frames, so the
// diagnostics flush and the virtualizer share one advancing clock.
beforeEach(() => {
  vi.useFakeTimers();
  clearConnectionDiagnostics();
  requests = [];
  vi.stubGlobal("fetch", vi.fn(async (_path: string, init: RequestInit) => {
    requests.push(JSON.parse(String(init.body)));
    return { ok: true, status: 204 };
  }));
});
afterEach(() => {
  cleanup();
  clearConnectionDiagnostics();
  vi.useRealTimers();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});
async function flushMinute() {
  await act(async () => { await vi.advanceTimersByTimeAsync(60_000); });
}

const event = (seq: number): HistoryEvent => ({
  conversation_id: conversation, seq, role: "primary", at: "2026-12-17T00:00:00Z", generation: 1,
  execution_id: "a", turn_id: "turn-" + seq, type: "agent.text", data: { text: "PRIVATE " + seq },
});
const page = (events: HistoryEvent[], extra: Partial<HistoryPage> = {}): HistoryPage => ({
  events, floor: 0, published_through: events.at(-1)?.seq ?? 0, next_before: events[0]?.seq ?? 1,
  next_after: events.at(-1)?.seq ?? 0, has_more: false, ...extra,
});

it("names why the earlier-history control is shown or hidden in the feed's order", () => {
  const base = { hasOlder: true, nearTop: true, failed: false, stalled: false, exhausted: false };
  expect(historyReason({ ...base, hasOlder: false, failed: true })).toBe("no_older");
  expect(historyReason({ ...base, nearTop: false, failed: true })).toBe("away_from_top");
  expect(historyReason({ ...base, failed: true, stalled: true })).toBe("retry");
  expect(historyReason({ ...base, stalled: true, exhausted: true })).toBe("stalled");
  expect(historyReason({ ...base, exhausted: true })).toBe("batch_limit");
  expect(historyReason(base)).toBe("auto_load");
});

// Production shape behind the review finding: a live session receives a
// forward page every few seconds while the connection drops and expires.
it("keeps connection events and one history record through a series of live forward pages", async () => {
  let history = mergePage(undefined, page([event(1), event(2)]), true);
  const feed = () => <ConversationFeed active sandbox={sandbox} conversationID={conversation}
    state={{ history, loadingOlder: false, loadOlder: vi.fn(), loadNewer: vi.fn(), open: vi.fn(), retryForward: vi.fn(), retryInitial: vi.fn() }}
    hidden={new Set()} composerOverlay={null} />;
  // jsdom has no layout: the viewport has its size before the feed mounts.
  vi.spyOn(Element.prototype, "clientHeight", "get").mockImplementation(function (this: Element) {
    return this.getAttribute("aria-label") === "Conversation events" ? 500 : 0;
  });
  const view = render(feed());
  await act(async () => { await vi.advanceTimersByTimeAsync(historySettleDelayMs); });

  for (let seq = 3; seq < 43; seq++) {
    // Live pages, including empty SSE catch-ups, are not history pages.
    history = mergePage(mergePage(history, page([event(seq)]), false), page([], { next_after: seq }), false);
    view.rerender(feed());
    await act(async () => { await vi.advanceTimersByTimeAsync(historySettleDelayMs * 2); });
    if (seq === 20) diagnoseConnection("workspace_disconnect", { workspace_state: "backing_off" });
  }
  diagnoseConnection("connection_expired", { state: "unavailable", reason_code: "verification_stale" });
  expect(history.pages).toBe(1);

  await flushMinute();
  const records = sent();
  const settled = records.filter(record => record.event === "history_settled");
  expect(settled).toHaveLength(1);
  expect(settled[0]).toMatchObject({ conversation_id: conversation, sandbox_id: sandbox, history_pages: 1, history_older: false, history_reason: "no_older" });
  expect(records.map(record => record.event)).toEqual(expect.arrayContaining(["workspace_disconnect", "connection_expired"]));
  expect(records.find(record => record.event === "browser_traffic_stats")).toMatchObject({ traffic: { diagnostics_dropped: 0 } });
  expect(JSON.stringify(records)).not.toContain("PRIVATE");
});

it("gives up the queued history slot instead of dropping a connection event", async () => {
  diagnoseConnection("history_settled", { conversation_id: conversation, history_pages: 3, history_reason: "stalled" });
  // Alternating states are distinct observations: together they fill the 19 slots.
  for (let i = 0; i < 18; i++) diagnoseConnection("workspace_state", { workspace_state: i % 2 ? "live" : "offline" });
  // The latest history state replaces the queued one instead of taking a slot.
  diagnoseConnection("history_settled", { conversation_id: conversation, history_pages: 4, history_reason: "retry" });
  diagnoseConnection("workspace_disconnect", { workspace_state: "backing_off" });
  await flushMinute();
  const records = sent();
  expect(records.filter(record => record.event === "workspace_state")).toHaveLength(18);
  expect(records.map(record => record.event)).toContain("workspace_disconnect");
  expect(records.map(record => record.event)).not.toContain("history_settled");
  expect(records.find(record => record.event === "browser_traffic_stats")).toMatchObject({ traffic: { diagnostics_dropped: 1 } });
});

// A feed opened in a background tab has no size at the first timer. The
// hook must report once the size appears, with no new history event, and
// afterwards only when the feed starts or stops filling the viewport.
it("reports a background feed once it is measured and only when filling changes", async () => {
  const settledRecords = () => sent().filter(record => record.event === "history_settled");
  const queued = () => vi.mocked(diagnoseConnection).mock.calls.filter(([event]) => event === "history_settled").length;
  const point: HistoryPagination = {
    conversationID: conversation, sandbox, pages: 1, before: 1, floor: 0, older: false, loading: false,
    button: false, reason: "no_older", firstContinuation: false, measured: false, fills: false,
  };
  const startedAt = performance.now();
  const hook = renderHook(({ pagination, posts }) => useHistorySettledObservation(pagination, posts),
    { initialProps: { pagination: point, posts: 2 } });
  // The flush runs every minute even with nothing queued. Each step first
  // ends the hook's quiet period and only then waits a whole flush period, so
  // the observation is always queued before the flush that sends it and never
  // meets a periodic flush due at the same instant.
  async function step(reports: boolean, change?: { pagination: HistoryPagination; posts: number }) {
    const before = { queued: queued(), sent: settledRecords().length };
    if (change) hook.rerender(change);
    await act(async () => { await vi.advanceTimersByTimeAsync(historySettleDelayMs - 1); });
    expect(queued()).toBe(before.queued);
    await act(async () => { await vi.advanceTimersByTimeAsync(1); });
    expect(queued()).toBe(before.queued + (reports ? 1 : 0));
    await flushMinute();
    expect(settledRecords()).toHaveLength(before.sent + (reports ? 1 : 0));
  }
  await step(false);

  await step(true, { pagination: { ...point, measured: true }, posts: 2 });
  expect(settledRecords()[0]).toMatchObject({ history_pages: 1, history_posts: 2, history_fills: false });

  // Live posts and other height changes are read, never a reason to report.
  await step(false, { pagination: { ...point, measured: true }, posts: 9 });

  await step(true, { pagination: { ...point, measured: true, fills: true }, posts: 9 });
  expect(settledRecords()[1]).toMatchObject({ history_posts: 9, history_fills: true });

  // Loading earlier history holds the report until the page settles.
  await step(false, { pagination: { ...point, measured: true, fills: true, pages: 2, loading: true }, posts: 9 });
  await step(true, { pagination: { ...point, measured: true, fills: true, pages: 2 }, posts: 12 });
  expect(settledRecords()[2]).toMatchObject({ history_pages: 2, history_posts: 12 });
  // The diagnostics clock is the fake timers' clock, never a frozen one.
  expect(performance.now() - startedAt).toBe(6 * (historySettleDelayMs + 60_000));
});
