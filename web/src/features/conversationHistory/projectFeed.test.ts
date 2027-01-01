import { describe, expect, it } from "vitest";
import type { HistorySource } from "./messageFilterCategories";
import { filterFeed, projectFeed } from "./projectFeed";
import { applyAgentContext, contextMeasurement } from "./useConversationSnapshot";
import { mergePage } from "./useConversationHistory";
import type { ConversationSnapshot, HistoryEvent, HistoryPage, HistoryPlacement } from "./types";

const at = "2026-10-25T00:30:00Z";
function event(seq: number, type: string, data: HistoryEvent["data"] = {}, extra: Partial<HistoryEvent> = {}): HistoryEvent {
  return { conversation_id: "room", role: "primary", generation: 1, execution_id: "a", turn_id: "turn", at, seq, type, data, ...extra };
}
const place = (anchor_seq: number, anchor_kind: HistoryPlacement["anchor_kind"], part: HistoryPlacement["part"], tool_start_seq?: number) =>
  ({ placement: { anchor_seq, anchor_kind, part, tool_start_seq } });
const anchor = event(1, "agent.text", { text: "I will investigate." }, place(1, "text", "text"));
const start = event(2, "agent.tool", { phase: "started", tool_id: "tool", input: "full input" }, place(1, "text", "tool_start", 2));
const complete = event(3, "agent.tool", { phase: "completed", tool_id: "tool", duration_ms: 0 }, place(1, "text", "tool_result", 2));
const done = event(4, "agent.turn", { phase: "completed", status: "completed" }, place(1, "text", "outcome"));
const page = (events: HistoryEvent[], extra: Partial<HistoryPage> = {}): HistoryPage => ({
  events, floor: 0, published_through: 4, next_before: events[0]?.seq ?? 1, next_after: 4, has_more: false, ...extra,
});

describe("the line of the work", () => {
  const turn = event(1, "agent.turn", { phase: "started" }, { agent: "claude", ...place(1, "standalone", "root") });
  const input = (seq: number) => event(seq, "user.input", { text: "Find out why", to: "primary" }, { role: undefined });
  const text = (seq: number) => event(seq, "agent.text", { text: "I will look." }, place(seq, "text", "text"));
  const started = (seq: number, anchor: number, kind: "text" | "working" = "text", extra: Partial<HistoryEvent> = {}) =>
    event(seq, "agent.tool", { phase: "started", name: "Bash" }, { ...place(anchor, kind, "tool_start", seq), ...extra });
  const ended = (seq: number, start: number, anchor: number, kind: "text" | "working" = "text", extra: Partial<HistoryEvent> = {}) =>
    event(seq, "agent.tool", { phase: "completed" }, { at: "2026-10-25T00:30:09Z", ...place(anchor, kind, "tool_result", start), ...extra });
  const finished = (seq: number) => event(seq, "agent.turn", { phase: "completed", status: "completed" }, place(seq, "standalone", "root"));
  const live = (...events: HistoryEvent[]) => projectFeed(events).filter(post => post.live).map(post => post.seq);

  it("has a bubble of its own before the first text, and then stands in the bubble of the latest one", () => {
    const [bubble, ...others] = projectFeed([turn]);
    expect(others).toEqual([]);
    expect(bubble).toMatchObject({ seq: 1, hideBody: true, tools: [], event: { role: "primary", agent: "claude" },
      live: { role: "primary", since: Date.parse(at), lost: false } });
    expect(projectFeed([turn, text(2)]).map(post => post.key)).toEqual(["room:anchor:2"]);
    expect(live(turn, text(2), started(3, 2), ended(4, 3, 2))).toEqual([2]);
    expect(live(turn, text(2), started(3, 2), ended(4, 3, 2), text(5))).toEqual([5]);
    expect(live(turn, text(2), started(3, 2), ended(4, 3, 2), finished(5))).toEqual([]);
  });

  it("thinks since the end of the last call", () => {
    expect(projectFeed([turn, text(2), started(3, 2), ended(4, 3, 2)])[0].live?.since).toBe(Date.parse("2026-10-25T00:30:09Z"));
  });

  it("moves to new text immediately but keeps the turn's clock", () => {
    const next = { ...text(4), at: "2026-10-25T00:30:05Z" };
    expect(projectFeed([turn, next])[0].live?.since).toBe(Date.parse(at));
    const events = [turn, text(2), started(3, 2), next];
    expect(live(...events)).toEqual([4]);
    expect(live(...events, started(5, 4))).toEqual([4]);
    const posts = projectFeed([...events, ended(5, 3, 2), { ...text(6), at: "2026-10-25T00:30:12Z" }]);
    expect(posts.at(-1)?.live?.since).toBe(Date.parse("2026-10-25T00:30:09Z"));
  });

  it("ignores late results of a previous turn when timing the next one", () => {
    const next = { ...turn, seq: 5, turn_id: "next", at: "2026-10-25T00:30:05Z" };
    const posts = projectFeed([turn, text(2), started(3, 2), finished(4), next, ended(6, 3, 2)]);
    expect(posts.filter(post => post.live).map(post => post.live?.since)).toEqual([Date.parse(next.at)]);
  });

  it("is absent until the start of a turn is confirmed", () => {
    expect(live(input(1))).toEqual([]);
    expect(live(text(1))).toEqual([]);
    // The start of a long turn is on a page that is not loaded: its calls confirm it.
    expect(live(text(11), started(12, 11), ended(13, 12, 11))).toEqual([11]);
    expect(live(text(11), started(12, 11), finished(13), ended(14, 12, 11))).toEqual([]);
  });

  it("does not infer a turn from a call after lost output", () => {
    const gap = event(1, "agent.output_gap", { reason: "line_too_long" });
    const events = [gap, text(2), started(3, 2)];
    expect(live(...events)).toEqual([2]);
    expect(live(...events, ended(4, 3, 2))).toEqual([]);
    expect(live(gap, { ...turn, seq: 2 }, text(3), started(4, 3), ended(5, 4, 3))).toEqual([3]);
  });

  it("stays above a message of the owner until the call ends, and goes on below it", () => {
    const before = [turn, text(2), started(3, 2), input(4)];
    expect(live(...before)).toEqual([2]);
    const after = projectFeed([...before, ended(5, 3, 2)]);
    expect(after.map(post => [post.seq, post.event.type, Boolean(post.live)])).toEqual([
      [2, "agent.text", false], [4, "user.input", false], [4, "agent.turn", true]]);
    expect(live(...before, ended(5, 3, 2), started(6, 6, "working"))).toEqual([6]);
  });

  it("is one for each of two agents", () => {
    const peer = { role: "peer", turn_id: "other" } as const;
    const posts = projectFeed([turn, text(2), started(3, 2), event(4, "agent.turn", { phase: "started" }, { ...peer, ...place(4, "standalone", "root") }),
      started(5, 5, "working", peer), ended(6, 3, 2)]);
    expect(posts.map(post => [post.seq, post.live?.role, post.tools.length])).toEqual([[2, "primary", 1], [5, "peer", 1]]);
  });

  it("tells when the connection is lost, and ends with the process", () => {
    const lost = event(5, "agent.stream", { state: "reconnecting" });
    const pause = [turn, text(2), started(3, 2), ended(4, 3, 2)];
    expect(projectFeed([...pause, lost])[0].live?.lost).toBe(true);
    expect(projectFeed([...pause, lost, event(6, "agent.stream", { state: "connected" })])[0].live?.lost).toBe(false);
    expect(live(...pause, lost, event(6, "agent.status", { state: "exited" }))).toEqual([]);
    expect(live(...pause, event(5, "conversation.status", { status: "stopped" }, { role: undefined }))).toEqual([]);
  });

  it("never shows thinking where a filter hides the calls, or the agent", () => {
    const posts = projectFeed([turn, text(2), started(3, 2)]);
    expect(filterFeed(posts, new Set(["tools"])).map(post => [post.seq, post.live])).toEqual([[2, undefined]]);
    expect(filterFeed(projectFeed([turn]), new Set(["tools"]))).toEqual([]);
    expect(filterFeed(projectFeed([turn]), new Set(["primary"]))).toEqual([]);
    expect(filterFeed(projectFeed([turn]), new Set(["peer"]))).toHaveLength(1);
  });

  it("is absent where the loaded history does not reach the present", () => {
    expect(projectFeed([turn], [], new Map(), false)).toEqual([]);
  });
});

describe("conversation feed anchors", () => {
  it("projects Ready only after activation or for legacy readiness events", () => {
    const statuses = [
      event(1, "conversation.status", { status: "active", reason: "sandbox_ready" }),
      event(2, "conversation.status", { status: "active", reason: "idle_stopped" }),
      event(3, "conversation.status", { status: "active", reason: "messenger_changed" }),
      event(4, "pair.resumed"),
      event(5, "conversation.status", { status: "active" }),
    ];
    expect(projectFeed(statuses).map(post => post.seq)).toEqual([1, 4, 5]);
  });

  it("keeps the reference key and openable tool when the root and tool start arrive later", () => {
    const first = mergePage(undefined, page([complete, done], {
      anchors: [{ seq: 1, kind: "text", role: "primary" }], has_more: true,
    }), true);
    const [partial] = projectFeed(first.events, first.anchors);
    expect(partial).toMatchObject({ seq: 1, continuation: true, outcome: done, tools: [{ continuation: true }] });
    const second = mergePage(first, page([anchor, start]), true);
    expect([first.pages, second.pages]).toEqual([1, 2]);
    expect(second.anchors).toEqual([]);
    const [full] = projectFeed(second.events, second.anchors);
    expect(full).toMatchObject({ seq: 1, key: partial.key, continuation: false, event: anchor, outcome: done });
    expect(full.tools).toMatchObject([{ key: partial.tools[0].key, event: start, updates: [complete] }]);
  });

  it("keeps proven placement through a duplicate and drops expired anchor references", () => {
    const first = mergePage(undefined, page([start, complete, done], {
      anchors: [{ seq: 1, kind: "text", role: "primary" }],
    }), true);
    const uncertain = { ...complete, placement: { part: "continuation", tool_start_seq: 2 } } as const;
    const second = mergePage(first, page([uncertain]), false);
    expect(second.events[1]).toEqual(complete);
    const pruned = mergePage(second, page([], { floor: 2 }), false);
    // Live and empty catch-up pages are not history pages.
    expect([first.pages, second.pages, pruned.pages]).toEqual([1, 1, 1]);
    expect(pruned.anchors).toEqual([]);
    expect(pruned.events.map(event => event.seq)).toEqual([3, 4]);
    expect(projectFeed(pruned.events).map(post => [post.seq, post.continuation])).toEqual([[3, true], [4, true]]);
  });

  it("uses one inherited card and joins it only to the proved outgoing anchor", () => {
    const scope = { turn_id: "turn", execution_id: "a", generation: 1 };
    const tools = Array.from({ length: 40 }, (_, i) => {
      const seq = 121 + i;
      const begin = i % 2 === 0;
      return event(seq, "agent.tool", { phase: begin ? "started" : "completed" }, {
        placement: { part: "continuation", inherited: "turn", inherited_before: 120,
          child_part: begin ? "tool_start" : "tool_result", tool_start_seq: begin ? seq : seq - 1 },
      });
    });
    const initial = mergePage(undefined, page(tools, { published_through: 160 }), true);
    const project = (history: ReturnType<typeof mergePage>) => projectFeed(history.events, history.anchors, history.edges);
    expect(project(initial)).toMatchObject([{ continuation: true, tools: Array.from({ length: 20 }, () => ({ updates: [{}] })) }]);

    const priorEvents = [anchor, event(120, "agent.context")];
    const edge = { role: "primary", scope, kind: "turn", anchor_kind: "text", anchor_seq: 1 } as const;
    const known = mergePage(initial, page(priorEvents, { anchor_edges: [edge] }), true);
    expect(project(known)).toMatchObject([{ seq: 1, continuation: false, event: anchor }]);
    expect(project(known)[0].tools).toHaveLength(20);

    // A different execution, a reset, or a gap at the page edge can't join.
    for (const older of [
      page(priorEvents, { anchor_edges: [{ ...edge, scope: { ...scope, execution_id: "old-execution" } }] }),
      page([anchor, event(120, "agent.process")], { anchor_edges: [] }),
      page([anchor, event(119, "agent.context")], { anchor_edges: [edge] }),
    ]) {
      const split = project(mergePage(initial, older, true));
      expect(split.map(post => [post.seq, post.continuation, post.tools.length])).toEqual([[1, false, 0], [121, true, 20]]);
    }
    const pruned = mergePage(known, page([], { floor: 1 }), false);
    expect(project(pruned)).toMatchObject([{ seq: 121, continuation: true }]);
  });

  it("renders an unknown continuation without associating it with a nearby anchor", () => {
    const unknown = event(3, "agent.tool", complete.data, { placement: { part: "continuation" } });
    const posts = projectFeed([anchor, start, unknown, done]);
    expect(posts.map(post => post.seq)).toEqual([1, 3]);
    expect(posts[0].tools[0].updates).toEqual([]);
    expect(posts[1].continuation).toBe(true);
    const provedStart = { ...unknown, placement: { part: "continuation", tool_start_seq: 2 } } as const;
    expect(projectFeed([anchor, start, provedStart])[0].tools[0].updates).toEqual([provedStart]);
  });

  it("uses the exact invocation reference only while its start is retained", () => {
    const reference = "a".repeat(64);
    const active = { ...start, placement: { ...start.placement!, tool_invocation_ref: reference } };
    const result = { ...complete, placement: { part: "continuation", tool_invocation_ref: reference } } as const;
    const unmatched = { ...result, placement: { ...result.placement, tool_invocation_ref: "b".repeat(64) } };
    expect(projectFeed([anchor, active, unmatched]).map(post => post.seq)).toEqual([1, 3]);

    const loaded = mergePage(undefined, page([anchor, active]), true);
    const updated = mergePage(loaded, page([result]), false);
    expect(projectFeed(updated.events)[0].tools[0].updates).toEqual([result]);
    const pruned = mergePage(updated, page([], { floor: active.seq }), false);
    expect(projectFeed(pruned.events)).toMatchObject([{ seq: result.seq, continuation: true }]);
  });

  it("renders chronological Thinking cards with their exact tool starts and late results", () => {
    const first = event(1, "agent.reasoning", { text: "First" }, place(1, "thinking", "root"));
    const note = event(2, "agent.reasoning", { text: "Continued" }, place(1, "thinking", "thinking"));
    const tool = event(3, "agent.tool", start.data, place(1, "thinking", "tool_start", 3));
    const next = event(4, "agent.reasoning", { text: "Second" }, place(4, "thinking", "root"));
    const nextTool = event(5, "agent.tool", start.data, place(4, "thinking", "tool_start", 5));
    const running = [first, note, tool, next, nextTool];
    expect(projectFeed(running).filter(post => post.live).map(post => post.seq)).toEqual([4]);
    const later = { ...tool, data: { ...tool.data, started_at: "2026-10-25T00:30:01Z" } };
    expect(projectFeed([first, note, later, next, nextTool]).filter(post => post.live).map(post => post.seq)).toEqual([1]);
    const late = event(6, "agent.tool", complete.data, place(1, "thinking", "tool_result", 3));
    const outcome = event(7, "agent.turn", done.data, place(4, "thinking", "outcome"));
    const posts = projectFeed([first, note, tool, next, nextTool, late, outcome]);
    expect(posts.map(post => [post.seq, post.thinking.map(note => note.seq), post.tools.map(tool => tool.seq)])).toEqual([
      [1, [2], [3]], [4, [], [5]],
    ]);
    expect(posts[0].tools[0].updates).toEqual([late]);
    expect(posts[0].outcome).toBeUndefined();
    expect(posts[1].outcome).toEqual(outcome);
    expect(filterFeed(posts, new Set(["tools"])).map(post => [post.seq, post.tools.length, post.outcome?.seq])).toEqual([
      [1, 0, undefined], [4, 0, 7],
    ]);
    expect(filterFeed(posts, new Set(["primary"]))).toEqual([]);
  });

  it("keeps interruption on the anchor selected by the history API", () => {
    const next = event(3, "agent.reasoning", { text: "Taking a different approach." }, place(3, "thinking", "root"));
    const interrupted = event(4, "agent.turn", { phase: "completed", status: "interrupted", duration_ms: 2100 },
      place(3, "thinking", "outcome"));
    const posts = filterFeed(projectFeed([anchor, start, next, interrupted]), new Set(["tools"]));
    expect(posts.map(post => [post.seq, post.outcome, post.replies])).toEqual([
      [1, undefined, []], [3, interrupted, []],
    ]);
  });

  it("ends pending tools from exactly the completed turn and accepts a late result", () => {
    const otherTurn = event(3, "agent.tool", start.data, { turn_id: "other", ...place(3, "working", "tool_start", 3) });
    const otherExecution = event(4, "agent.tool", start.data, { execution_id: "other", ...place(4, "working", "tool_start", 4) });
    const peer = event(5, "agent.tool", start.data, { role: "peer", ...place(5, "working", "tool_start", 5) });
    const next = event(6, "agent.reasoning", { text: "New approach." }, place(6, "thinking", "root"));
    const outcome = event(7, "agent.turn", done.data, place(6, "thinking", "outcome"));
    const events = [anchor, start, otherTurn, otherExecution, peer, next, outcome];
    const posts = projectFeed(events);
    expect(posts.map(post => [post.seq, post.tools[0]?.toolStatus])).toEqual([
      [1, "ended"], [3, undefined], [4, undefined], [5, undefined], [6, undefined],
    ]);
    const late = { ...complete, seq: 8 };
    const [first] = projectFeed([...events, late]);
    expect(first.tools[0].updates).toEqual([late]);
    expect(first.tools[0].toolStatus).toBeUndefined();
  });

  it("separates tool ID reuse after restart and shows a lost connection only for open tools", () => {
    expect(projectFeed([anchor, start, event(3, "agent.stream", { state: "reconnecting" })])[0].tools[0].toolStatus)
      .toBe("reconnecting");
    const restart = { generation: 2, execution_id: "b" };
    const next = event(6, "agent.tool", { phase: "started", tool_id: "tool" }, { ...restart, ...place(6, "working", "tool_start", 6) });
    const outcome = event(7, "agent.tool", { phase: "completed", tool_id: "tool" }, { ...restart, ...place(6, "working", "tool_result", 6) });
    const posts = projectFeed([anchor, start, event(5, "agent.process", {}, restart), next, outcome]);
    expect(posts[0].tools[0].toolStatus).toBe("ended");
    expect(posts[2].tools[0].updates).toEqual([outcome]);
    expect(posts[2].tools[0].toolStatus).toBeUndefined();
    expect(posts[2].hideBody).toBe(true);
  });

  it("keeps Plan out of the anchor card and updates it in place", () => {
    const posts = projectFeed([
      anchor, start, event(3, "agent.todo", { items: [{ text: "Read docs", status: "pending" }] }),
      event(4, "agent.todo", { items: [] }),
    ]);
    expect(posts).toHaveLength(2);
    expect(posts[0].tools[0].seq).toBe(2);
    expect(posts[1].event.data?.items).toEqual([]);
  });

  it("keeps owner messages and terminal exceptions at the root", () => {
    const input = event(3, "user.input", { text: "Try again", to: "primary" }, { role: undefined });
    const outcomes = ["failed", "lost", "unknown"].map((status, index) =>
      event(index + 4, "agent.turn", { status, phase: "completed" }, place(index + 4, "standalone", "root")));
    const posts = projectFeed([anchor, input, ...outcomes]);
    expect(posts.map(post => post.event)).toEqual([anchor, input, ...outcomes]);
    expect(filterFeed(posts, new Set(["input"])).map(post => post.event)).toEqual([anchor, ...outcomes]);
  });

  it("preserves visible replies in their original card when the root source is hidden", () => {
    const peerReply = event(2, "agent.text", { text: "Peer narration." }, { role: "peer", ...place(1, "text", "text") });
    const [root] = projectFeed([anchor, peerReply, done]);
    const visible = filterFeed([root], new Set(["primary"]));
    expect(visible).toHaveLength(1);
    expect(visible[0]).toMatchObject({ key: root.key, seq: 1, hideBody: true, replies: [{ event: peerReply }] });
    expect(visible[0].outcome).toBeUndefined();
  });

  it("shows and hides a shared file with the agent that sent it", () => {
    const file = (seq: number, extra: Partial<HistoryEvent>) => event(seq, "agent.file.export", { name: "report.pdf", size: 12 }, extra);
    const attached = file(2, place(1, "text", "text"));
    const peerAttached = file(3, { role: "peer", ...place(1, "text", "text") });
    const own = file(5, {});
    const peerOwn = file(6, { role: "peer" });
    const posts = projectFeed([anchor, attached, peerAttached, own, peerOwn]);
    const shown = (...hidden: HistorySource[]) =>
      filterFeed(posts, new Set(hidden)).map(post => [post.seq, Boolean(post.hideBody), post.replies.map(reply => reply.event.seq)]);
    expect(shown("system")).toEqual([[1, false, [2, 3]], [5, false, []], [6, false, []]]);
    expect(shown("system", "peer")).toEqual([[1, false, [2]], [5, false, []]]);
    expect(shown("primary")).toEqual([[1, true, [3]], [6, false, []]]);
  });

  it("keeps delivery updates on the message and ignores updates without a loaded match", () => {
    const sandboxMessage = event(1, "sandbox.message", { message_id: "outside", direction: "received", text: "From a sandbox." });
    const delivered = event(2, "message.delivered", { message_id: "outside", to: "primary" });
    const orphanedEdit = event(3, "message.edited", { message_id: "older", text: "An edit without its message." });
    const missingID = event(4, "message.sending", { to: "primary" });
    const otherConversation = event(5, "message.unknown", { message_id: "outside" }, { conversation_id: "another-room" });
    const updates = [delivered, orphanedEdit, missingID, otherConversation];
    expect(projectFeed(updates)).toEqual([]);
    const posts = projectFeed([sandboxMessage, ...updates]);
    expect(posts.map(post => post.event)).toEqual([sandboxMessage]);
    expect(posts[0].updates).toEqual([delivered]);
  });

  it("filters peer and sandbox messages together while preserving agent text", () => {
    const message = event(3, "message", { message_id: "m", from: "primary", to: "peer", text: "Please review." });
    const dropped = event(4, "message.dropped", { message_id: "m", reason: "unavailable" });
    const reply = event(5, "message", { from: "peer", to: "primary", text: "Reviewed." }, { role: "peer" });
    const refusal = event(6, "message.refused", { from: "peer", to: "primary", reason: "Try again." }, { role: "peer" });
    const sandboxMessage = event(7, "sandbox.message", { text: "Another sandbox." });
    const posts = projectFeed([anchor, start, message, dropped, reply, refusal, sandboxMessage]);
    expect(filterFeed(posts, new Set(["tools"]))[0].tools).toHaveLength(0);
    const visible = filterFeed(posts, new Set(["primary", "peer"]));
    expect(visible.map(post => post.event.seq)).toEqual([3, 5, 6, 7]);
    expect(visible[0].updates).toEqual([dropped]);
    expect(filterFeed(posts, new Set(["peers"])).map(post => post.event.seq)).toEqual([1]);
  });
});

it("updates context only after the saved watermark and for the matching process", () => {
  const snapshot: ConversationSnapshot = {
    id: "room", session_id: "sandbox", state_seq: 8, status: "active",
    participants: [
      { role: "primary", generation: 1, execution_id: "a", agent: { kind: "codex" }, context: { used: 20, window: 100 } },
      { role: "peer", generation: 2, execution_id: "b", agent: { kind: "claude" }, context: { used: 30, threshold: 150, percentage_base: "threshold" } },
    ],
  };
  const context = applyAgentContext(snapshot, [
    event(8, "agent.context", { used: 2, window: 100 }),
    event(9, "agent.context", { used: 50, window: 100 }),
    event(10, "agent.context", { used: 5 }, { role: "peer", generation: 2, execution_id: "other" }),
  ]);
  expect(context.participants.map(participant => contextMeasurement(participant.context)?.percentage)).toEqual([50, 20]);
  expect(contextMeasurement({ used: 0, window: 100 })?.percentage).toBe(0);
  expect(contextMeasurement({ used: 50 })?.percentage).toBeUndefined();
  expect(applyAgentContext(snapshot, [event(10, "agent.process", {}, { generation: 2, execution_id: "c" })]).participants[0].context)
    .toBeUndefined();
});

describe("instructions of the agents", () => {
  const started = (seq: number, generation: number, instructions?: string, role: "primary" | "peer" = "primary") =>
    event(seq, "agent.process", { reason: "started_for_input", ...(instructions === undefined ? {} : { instructions }) }, { generation, role });
  const shown = (events: HistoryEvent[]) => projectFeed(events).map(post => [post.seq, post.instructions]);

  it("shows the first start of each role only when it has a text", () => {
    expect(shown([started(1, 1, "Rules A"), started(2, 1, "Rules B", "peer")])).toEqual([[1, "Rules A"], [2, "Rules B"]]);
    expect(shown([started(1, 1), started(2, 1, "", "peer")])).toEqual([]);
  });

  it("repeats them on a restart only when they changed for that role", () => {
    expect(shown([started(1, 1, "Rules A"), started(2, 1, "Rules B", "peer"), started(3, 2, "Rules A"), started(4, 2, "Rules C", "peer")]))
      .toEqual([[1, "Rules A"], [2, "Rules B"], [3, undefined], [4, "Rules C"]]);
    // A resumed Codex thread has no text: the one before it still counts.
    expect(shown([started(1, 1, "Rules A"), started(2, 2), started(3, 3, "Rules A")]))
      .toEqual([[1, "Rules A"], [2, undefined], [3, undefined]]);
  });

  it("shows them on a restart while the text before it is not loaded", () => {
    const restart = started(9, 2, "Rules A");
    expect(shown([restart])).toEqual([[9, "Rules A"]]);
    expect(shown([started(1, 1, "Rules A"), restart])).toEqual([[1, "Rules A"], [9, undefined]]);
  });

  it("belongs to the system notices", () => {
    expect(filterFeed(projectFeed([started(1, 1, "Rules A")]), new Set(["primary", "input"]))).toHaveLength(1);
    expect(filterFeed(projectFeed([started(1, 1, "Rules A")]), new Set(["system"]))).toEqual([]);
  });
});

describe("questions in the feed", () => {
  const asked = event(3, "user.question", { question_id: 17, phase: "asked", question: "Which one?" });
  const call = (seq: number, name: string, output: string, placed = true) => [
    event(seq, "agent.tool", { phase: "started", name, tool_id: `t${seq}` }, placed ? place(1, "text", "tool_start", seq) : {}),
    event(seq + 1, "agent.tool", { phase: "completed", name, tool_id: `t${seq}`, output }, { placement: {
      ...(placed ? place(1, "text", "tool_result").placement : { part: "tool_result" }), tool_start_seq: seq } as HistoryPlacement }),
  ];

  it.each([
    ["ask_user", "Question #17 is open."],
    ["close_question", "Question #17 is closed."],
    ["request_merge", "Merge request !4 is #17. Pandbox watches it."],
  ])("shows Thinking below the last question of the turn after hiding %s", (name, output) => {
    const turn = event(1, "agent.turn", { phase: "started" });
    const hidden = (seq: number, name: string, output: string) => [
      event(seq, "agent.tool", { phase: "started", name }, place(seq, "working", "tool_start", seq)),
      event(seq + 2, "agent.tool", { phase: "completed", output }, place(seq, "working", "tool_result", seq)),
    ];
    const [start, end] = hidden(2, name, output);
    const events = [turn, start, asked, end];
    expect(projectFeed(events).map(post => post.key)).toEqual(["room:question:17", "room:live:primary"]);

    const [next, result] = hidden(5, "ask_user", "Question #18 is open.");
    const second = event(6, "user.question", { question_id: 18, phase: "asked", question: "How many?" });
    const other = event(8, "user.question", { question_id: 19, phase: "asked", question: "When?" }, { role: "peer" });
    expect(projectFeed([...events, next, second, result, other]).map(post => post.key)).toEqual([
      "room:question:17", "room:question:18", "room:live:primary", "room:question:19",
    ]);
  });

  it("closes the card in place", () => {
    const answered = event(9, "user.question", { question_id: 17, phase: "answered", choice: 1 });
    expect(projectFeed([asked, answered])).toMatchObject([{ key: "room:question:17", seq: 3, updates: [answered] }]);
    // The question itself may be on a page that is not loaded.
    expect(projectFeed([answered])).toMatchObject([{ key: "room:question:17", seq: 9 }]);
  });

  it.each([true, false])("hides the call the card stands for, anchored: %s", placed => {
    const posts = projectFeed([
      ...placed ? [anchor] : [], asked,
      ...call(4, "mcp__pandbox-peer__ask_user", "Question #17 is open.", placed),
      ...call(6, "pandbox-peer.close_question", "Question #17 is closed.", placed),
    ]);
    expect(posts.map(post => post.event.type)).toEqual(placed ? ["agent.text", "user.question"] : ["user.question"]);
    expect(posts.flatMap(post => post.tools)).toEqual([]);
  });

  it("hides the call that asked to accept a merge request", () => {
    const posts = projectFeed([
      event(3, "user.question", { question_id: 18, phase: "checks", question: "!12 in team/api", merge_url: "https://gitlab.example/mr/12" }),
      ...call(4, "mcp__pandbox-peer__request_merge", "Merge request !12 is #18. Pandbox watches it.", false),
      ...call(6, "mcp__pandbox-peer__request_merge", "The merge request is not watched. It is already #18: its messages arrive on their own.", false),
      ...call(8, "mcp__pandbox-peer__close_question", "Merge request #18 is not watched any more. Nothing changed in GitLab.", false),
    ]);
    expect(posts.map(post => post.seq)).toEqual([3, 6]);
  });

  it("keeps refused calls, calls without a card and other tools", () => {
    const posts = projectFeed([
      asked,
      ...call(4, "mcp__pandbox-peer__ask_user", "Too many open questions.", false),
      ...call(6, "mcp__pandbox-peer__ask_user", "Question #16 is open.", false),
      ...call(8, "Bash", "Question #17 is open.", false),
    ]);
    expect(posts.map(post => post.seq)).toEqual([3, 4, 6, 8]);
  });
});
