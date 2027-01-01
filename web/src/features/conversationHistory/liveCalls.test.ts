import { expect, it } from "vitest";
import { callsDuration, liveCall, nextShown, type LiveCall, type ShownCall } from "./liveCalls";
import { projectFeed } from "./projectFeed";
import { mergePage } from "./useConversationHistory";
import type { HistoryEvent } from "./types";

const running = (key: string, start: number): LiveCall => ({ key, start });
const ended = (key: string, start: number, end: number, receivedAt = end): LiveCall => ({ key, start, end, receivedAt });

/** Shows the calls at each moment, and again whenever the line asks for it. */
function play(steps: [now: number, calls: LiveCall[]][], until: number) {
  let shown: ShownCall | undefined;
  const changes: [number, string][] = [];
  const show = (now: number, calls: LiveCall[]) => {
    const next = nextShown(shown, calls, now);
    if (!shown || next.call !== shown.call) changes.push([now, next.call ?? "Thinking"]);
    shown = next;
  };
  steps.forEach(([now, calls], index) => {
    show(now, calls);
    const end = steps[index + 1]?.[0] ?? until;
    while (shown?.wake !== undefined && shown.wake < end) show(shown.wake, calls);
  });
  return changes;
}

it("keeps the last call for a second after its end", () => {
  expect(play([[0, [running("a", 0)]], [5000, [ended("a", 0, 5000)]]], 9000)).toEqual([[0, "a"], [6000, "Thinking"]]);
});

it("shows a new call at once after a call that was seen for long enough", () => {
  expect(play([[0, [running("a", 0)]], [5000, [ended("a", 0, 5000)]], [5200, [ended("a", 0, 5000), running("b", 5200)]]], 9000))
    .toEqual([[0, "a"], [5200, "b"]]);
});

it("changes the words no sooner than after 0.6 seconds and then shows the newest call", () => {
  const a = ended("a", 0, 100), b = ended("b", 100, 200);
  expect(play([[0, [running("a", 0)]], [100, [a, running("b", 100)]], [200, [a, b, running("c", 200)]]], 5000))
    .toEqual([[0, "a"], [600, "c"]]);
});

it("shows a call that began and ended between two updates", () => {
  const a = ended("a", 0, 1000);
  expect(play([[0, [running("a", 0)]], [1000, [a]], [1100, [a, ended("b", 1010, 1090, 1100)]]], 5000))
    .toEqual([[0, "a"], [1100, "b"], [2100, "Thinking"]]);
});

it("shows the call that started last of those that still run", () => {
  const both = [running("a", 0), running("b", 1000)];
  expect(play([[1000, both], [3000, [both[0], ended("b", 1000, 3000)]], [7000, [ended("a", 0, 7000), ended("b", 1000, 3000)]]], 9000))
    .toEqual([[1000, "b"], [3000, "a"], [8000, "Thinking"]]);
});

it("says at once what goes on when the chat opens later", () => {
  const history = { key: "a", start: 0, end: 5000 };
  expect(play([[5400, [history]]], 20_000)).toEqual([[5400, "Thinking"]]);
  expect(play([[9000, [ended("a", 0, 5000)]]], 20_000)).toEqual([[9000, "Thinking"]]);
});

it("holds a live result for a second from receipt even if the clocks disagree", () => {
  expect(play([[0, [running("a", 0)]], [5000, [ended("a", 0, 1000, 5000)]]], 9000)).toEqual([[0, "a"], [6000, "Thinking"]]);
});

it("leaves a call that the history no longer shows", () => {
  expect(play([[0, [running("a", 0)]], [100, []]], 5000)).toEqual([[0, "a"], [100, "Thinking"]]);
});

const base = Date.parse("2026-10-25T00:30:00Z");
function calls(...times: [start: number, end?: number][]) {
  const event = (seq: number, type: string, ms: number, data: HistoryEvent["data"], part: "text" | "tool_start" | "tool_result", tool_start_seq?: number): HistoryEvent => ({
    conversation_id: "room", role: "primary", generation: 1, execution_id: "a", turn_id: "turn", at: new Date(base + ms).toISOString(), seq, type, data,
    placement: { anchor_seq: 1, anchor_kind: "text", part, tool_start_seq } });
  return projectFeed([event(1, "agent.text", 0, { text: "I will look." }, "text"), ...times.flatMap(([start, end], index) => {
    const seq = 2 + index * 2;
    return [event(seq, "agent.tool", start, { phase: "started" }, "tool_start", seq),
      ...(end === undefined ? [] : [event(seq + 1, "agent.tool", end, { phase: "completed" }, "tool_result", seq)])];
  })])[0];
}

it("holds a first call received with its result only once, without changing the events", () => {
  const [tool] = calls([0, 150]).tools;
  const events = [tool.event, ...tool.updates];
  const page = { events, floor: 0, next_after: 3, next_before: 2, published_through: 3, has_more: false };
  const past = mergePage(undefined, page, true);
  const live = mergePage(undefined, page, false, 5000);
  const replay = mergePage(live, page, false, 5600);
  expect(mergePage(past, page, false, 5000).receivedAt?.size).toBe(0);
  expect(replay.events).toEqual(past.events);
  const [post] = projectFeed(replay.events, replay.anchors, replay.edges, true, replay.receivedAt);
  const call = liveCall(post.tools[0]);
  expect(call.receivedAt).toBe(5000);
  expect(play([[5000, [call]], [5600, [call]]], 9000)).toEqual([[5000, call.key], [6000, "Thinking"]]);
  const catchingUp = mergePage(past, { ...page, has_more: true }, false, 5000);
  expect(mergePage(catchingUp, page, false, 5600).receivedAt?.size).toBe(0);
  expect(mergePage(replay, { ...page, floor: 3 }, false).receivedAt?.size).toBe(0);
});

it.each([
  ["rounds to a second", calls([1000, 2000], [3000, 43_600]), "43 s"],
  ["ends with the call that ended last", calls([1000, 9000], [2000, 3000]), "8 s"],
  ["is at least a second", calls([1000, 1040]), "1 s"],
  ["counts minutes", calls([1000, 66_000]), "1:05"],
  ["is absent without an end", calls([1000, 2000], [3000]), undefined],
  ["is absent without the earlier calls", { ...calls([1000, 2000]), continuation: true }, undefined],
])("the time of all calls %s", (_, row, duration) => {
  expect(callsDuration(row)).toBe(duration);
});
