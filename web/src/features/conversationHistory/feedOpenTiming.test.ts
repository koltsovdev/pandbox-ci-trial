// @vitest-environment jsdom
import { cleanup, renderHook } from "@testing-library/react";
import { StrictMode, type ReactNode } from "react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";

const transport = vi.hoisted(() => ({ epoch: 1 as number | undefined, reports: [] as unknown[] }));
vi.mock("../../connectionDiagnostics", () => ({
  feedOpenEpoch: () => transport.epoch,
  reportFeedOpen: (sample: unknown, epoch: number) => transport.reports.push({ ...(sample as object), epoch }),
}));
const { failFeedHistory, interruptFeedOpen, lastSavedSeq, markFeedHistory, opensFeed, startFeedOpen, startInitialFeed, useFeedOpenAttempt, useFeedOpenShown } = await import("./feedOpenTiming");

let now = 0;
let frames: FrameRequestCallback[] = [];
let visibility: DocumentVisibilityState = "visible";
const frame = () => { const queued = frames; frames = []; for (const callback of queued) callback(now); };
const rect = (top: number, bottom: number) => ({ top, bottom, height: bottom - top, left: 0, right: 100, width: 100, x: 0, y: top, toJSON: () => ({}) }) as DOMRect;

// A feed viewport from 0 to 500 px with rows placed by data-seq.
function feed(rows: Record<number, [number, number]>) {
  const viewport = document.createElement("div");
  viewport.getBoundingClientRect = () => rect(0, 500);
  for (const [seq, [top, bottom]] of Object.entries(rows)) {
    const row = document.createElement("li");
    row.dataset.seq = seq;
    row.getBoundingClientRect = () => rect(top, bottom);
    viewport.append(row);
  }
  document.body.append(viewport);
  return { current: viewport };
}
function open(sandbox: string, conversation?: string, wrapper?: (props: { children: ReactNode }) => ReactNode) {
  return renderHook(({ id }) => useFeedOpenAttempt(sandbox, true, id), { initialProps: { id: conversation }, wrapper });
}
const hide = (state: DocumentVisibilityState) => { visibility = state; document.dispatchEvent(new Event("visibilitychange")); };

beforeEach(() => {
  vi.useFakeTimers();
  now = 0; frames = []; visibility = "visible"; transport.epoch = 1; transport.reports = [];
  vi.spyOn(performance, "now").mockImplementation(() => now);
  vi.spyOn(document, "visibilityState", "get").mockImplementation(() => visibility);
  vi.stubGlobal("requestAnimationFrame", (callback: FrameRequestCallback) => frames.push(callback));
  vi.stubGlobal("cancelAnimationFrame", () => { frames = []; });
});
afterEach(() => {
  transport.epoch = undefined;
  startFeedOpen("reset", 0);
  cleanup(); document.body.replaceChildren(); vi.useRealTimers(); vi.restoreAllMocks(); vi.unstubAllGlobals();
  transport.reports = [];
});

it("measures only a click that opens a headless feed anew", () => {
  const headless = { id: "a", launch_mode: "headless" } as const;
  const elsewhere = { kind: "sandbox", sandboxId: "b" } as const;
  expect(opensFeed(headless, elsewhere)).toBe(true);
  expect(opensFeed(headless, { kind: "sandbox", sandboxId: "a", historyId: "h" })).toBe(true);
  expect(opensFeed(headless, { kind: "sandbox", sandboxId: "a" })).toBe(false);
  expect(opensFeed({ id: "a", launch_mode: "interactive" }, elsewhere)).toBe(false);
  expect(opensFeed({ ...headless, incompatibility: {} as never }, elsewhere)).toBe(false);
});

it("targets the last saved post, never a pending send after it", () => {
  const pending = { seq: Number.MAX_SAFE_INTEGER, local: {} };
  expect(lastSavedSeq([{ seq: 5 }, { seq: 7 }, pending, pending])).toBe(7);
  expect(lastSavedSeq([pending])).toBeUndefined();
  expect(lastSavedSeq([])).toBeUndefined();
});

it("measures from the click to the last saved post seen in two frames", () => {
  startFeedOpen("a", 10);
  now = 40; const attempt = open("a", "c");
  now = 45; markFeedHistory("c", "history_request_ms");
  now = 90; markFeedHistory("c", "history_ms");
  // The pending row is drawn, but the saved post 7 is under the 80 px composer.
  const viewport = feed({ 7: [400, 460], 8: [460, 470] });
  const shown = renderHook(({ inset }) => useFeedOpenShown("c", viewport, 7, inset, true, false), { initialProps: { inset: 80 } });
  for (let index = 0; index < 5; index++) { now += 16; frame(); }
  expect(transport.reports).toEqual([]);
  shown.rerender({ inset: 40 });
  now = 200; frame();
  now = 216; frame();
  expect(transport.reports).toEqual([{ entry: "sidebar", outcome: "shown", elapsed_ms: 190, conversation_ms: 30,
    history_request_ms: 35, history_ms: 80, epoch: 1 }]);
  attempt.unmount(); vi.advanceTimersByTime(0);
  expect(transport.reports).toHaveLength(1);
});

it("needs the same row in both frames and a visible document", () => {
  startFeedOpen("a", 0); open("a", "c");
  const viewport = feed({ 3: [100, 200] });
  renderHook(() => useFeedOpenShown("c", viewport, 3, 0, true, false));
  now = 10; frame();
  // A remounted row starts the confirmation again.
  viewport.current.querySelector("li")!.replaceWith(Object.assign(viewport.current.querySelector("li")!.cloneNode(), { getBoundingClientRect: () => rect(100, 200) }));
  now = 20; frame();
  expect(transport.reports).toEqual([]);
  hide("hidden");
  expect(transport.reports).toEqual([{ entry: "sidebar", outcome: "hidden", elapsed_ms: 20, conversation_ms: 0, epoch: 1 }]);
});

it("ends A, B and A again once each and keeps a Strict Mode remount", () => {
  startFeedOpen("a", 0);
  const first = open("a", undefined, StrictMode);
  vi.advanceTimersByTime(0);
  expect(transport.reports).toEqual([]);
  startFeedOpen("b", 30); first.unmount(); open("b");
  startFeedOpen("a", 50); vi.advanceTimersByTime(0);
  expect(transport.reports.map(report => (report as { outcome: string }).outcome)).toEqual(["interrupted", "interrupted"]);
  now = 55; open("a", "c");
  now = 60; failFeedHistory("c");
  expect(transport.reports.at(-1)).toMatchObject({ outcome: "error", elapsed_ms: 10, conversation_ms: 5 });
  expect(transport.reports).toHaveLength(3);
});

it("counts an empty feed only when no automatic page can fill it", () => {
  startFeedOpen("a", 0); open("a", "c");
  const viewport = feed({});
  const shown = renderHook(({ settled }) => useFeedOpenShown("c", viewport, undefined, 0, true, settled), { initialProps: { settled: false } });
  expect(transport.reports).toEqual([]);
  now = 70; shown.rerender({ settled: true });
  expect(transport.reports).toEqual([{ entry: "sidebar", outcome: "empty", elapsed_ms: 70, conversation_ms: 0, epoch: 1 }]);
  startFeedOpen("b", 100);
  renderHook(() => useFeedOpenAttempt("b", true, undefined, true));
  expect(transport.reports.at(-1)).toMatchObject({ outcome: "empty", elapsed_ms: 0 });
});

it("ends an attempt that an access check hides as interrupted", () => {
  startFeedOpen("a", 0); open("a", "c");
  now = 25; interruptFeedOpen();
  interruptFeedOpen();
  markFeedHistory("c", "history_ms");
  expect(transport.reports).toEqual([{ entry: "sidebar", outcome: "interrupted", elapsed_ms: 25, conversation_ms: 0, epoch: 1 }]);
});

it("gives up after a minute and measures nothing while Manager keeps it off", () => {
  startFeedOpen("a", 0); open("a");
  now = 60_000; vi.advanceTimersByTime(60_000);
  expect(transport.reports).toEqual([{ entry: "sidebar", outcome: "timeout", elapsed_ms: 60_000, epoch: 1 }]);
  transport.epoch = undefined;
  startFeedOpen("b", 70_000); open("b", "c");
  markFeedHistory("c", "history_ms"); failFeedHistory("c"); vi.advanceTimersByTime(120_000);
  expect(transport.reports).toHaveLength(1);
});

it("distinguishes initial navigation, reload, home and a click from Questions", () => {
  let type = "navigate";
  vi.stubGlobal("performance", { now: () => now, getEntriesByType: () => [{ type }] });
  now = 120;
  renderHook(() => useFeedOpenAttempt("a", true, undefined, true, true), { wrapper: StrictMode });
  startInitialFeed("b", "home");
  interruptFeedOpen();
  type = "reload";
  startInitialFeed("c", "direct");
  interruptFeedOpen();
  startFeedOpen("d", 100, "questions");
  interruptFeedOpen();
  expect(transport.reports).toMatchObject([
    { entry: "direct", outcome: "empty", elapsed_ms: 120 },
    { entry: "home", elapsed_ms: 120 },
    { entry: "reload", elapsed_ms: 120 },
    { entry: "questions", elapsed_ms: 20 },
  ]);
});
