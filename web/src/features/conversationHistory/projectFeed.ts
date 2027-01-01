import { answerCell, type AnswerCell } from "./answerCell";
import { buildHistoryRows, historySource, isRestart, questionNumber, textField, toolDetails, type HistoryRow } from "./rows";
import type { HistorySource } from "./messageFilterCategories";
import { inheritedRoots } from "./historyAnchors";
import { callTimes } from "./liveCalls";
import { matchPendingSends, type PendingSend } from "./outbox";
import type { HistoryAnchor, HistoryEvent, HistoryPageEdges } from "./types";

export type FeedPost = HistoryRow & {
  seq: number;
  cell?: AnswerCell;
  anchored?: boolean;
  continuation?: boolean;
  hideBody?: boolean;
  outcome?: HistoryEvent;
  tools: FeedPost[];
  thinking: FeedPost[];
  replies: FeedPost[];
  toolStatus?: "ended" | "reconnecting";
  connectionLostAt?: string;
  receivedAt?: number;
  /** The agent works here now: since when it thinks, and whether its connection is lost. */
  live?: { role: HistoryEvent["role"]; since: number; lost: boolean };
  updatedAt?: string;
  // The text Pandbox gave this process, when the row shows it.
  instructions?: string;
  // local: a send the history does not show yet (outbox.ts).
  local?: LocalSend;
};

export type LocalSend = { send: PendingSend; retry: () => void; restore: () => void };

type PendingRows = {
  sends: readonly PendingSend[];
  aliases: ReadonlyMap<string, string>;
  retry: (localKey: string) => void;
  restore: (localKey: string) => void;
};

// withPendingRows puts the client's pending sends after the stored rows, as
// rows of the same list. A stored user.input that matches a pending send (by
// its client_ref, or by the message ID of its 202) replaces it and takes its
// render key, so the row stays where it is and is never shown twice.
// Matching never uses the text: two sends of the same words are two rows.
export function withPendingRows(rows: FeedPost[], events: readonly HistoryEvent[], conversationID: string,
  pending: PendingRows, showInput: boolean): FeedPost[] {
  const { waiting, aliases } = matchPendingSends(pending.sends, events, pending.aliases);
  const prefix = `${conversationID}:message:`;
  const merged = aliases.size ? rows.map(row => {
    const alias = row.key.startsWith(prefix) ? aliases.get(row.key.slice(prefix.length)) : undefined;
    return alias ? { ...row, key: alias } : row;
  }) : rows;
  if (!showInput || !waiting.length) return merged;
  return [...merged, ...waiting.map((send): FeedPost => ({
    key: send.localKey,
    seq: Number.MAX_SAFE_INTEGER,
    event: {
      conversation_id: conversationID, seq: Number.MAX_SAFE_INTEGER, type: "user.input", at: send.at,
      data: { to: "primary", text: send.text, client_ref: send.ref,
        ...(send.attachments ? { attachments: send.attachments } : {}),
        ...(send.messageID ? { message_id: send.messageID } : {}) },
    },
    updates: [], tools: [], thinking: [], replies: [],
    local: { send, retry: () => pending.retry(send.localKey), restore: () => pending.restore(send.localKey) },
  }))];
}

const processEnded = new Set(["exited", "idle", "unavailable", "restarting", "stopped"]);
const terminalConversations = new Set(["failed", "stopped"]);
const cancelOutcomes = new Set(["completed", "failed", "unknown", "noop"]);

function isRenderable(event: HistoryEvent) {
  const { type, data } = event;
  switch (type) {
    case "user.input":
    case "user.question":
    case "message":
    case "message.refused":
    case "sandbox.message":
    case "sandbox.message.refused":
    case "pair.resumed":
    case "agent.tool":
    case "agent.todo":
    case "agent.compact":
    case "agent.notice":
    case "agent.output_gap":
    case "agent.file.export":
    case "agent.messenger":
      return true;
    case "agent.reasoning":
    case "agent.text":
      return Boolean(textField(data, "text")?.trim());
    case "agent.turn":
      return data?.phase !== "started";
    case "agent.process":
      return isRestart(event) || Boolean(textField(data, "instructions"));
    case "agent.status":
      return data?.state === "exited" || data?.state === "unavailable" ||
        data?.reason === "start_failed" || data?.reason === "agent_error";
    case "conversation.status":
      return terminalConversations.has(String(data?.status)) ||
        data?.status === "active" && (data.reason === "sandbox_ready" || data.reason === undefined);
    case "operation.state":
      return data?.kind === "cancel" && cancelOutcomes.has(String(data.state));
    default:
      return false;
  }
}

function postFor(row: HistoryRow): FeedPost {
  return { ...row, seq: row.event.seq, cell: answerCell(row), tools: [], thinking: [], replies: [] };
}

// A turn that has started and not ended. Its next call goes to the bubble of
// the latest text, or to a new one after a message of the owner.
type OpenTurn = { id?: string; agent?: string; since: number; after: HistoryEvent; root?: number | string };

type Participant = {
  generation: number; tools: FeedPost[]; lostAt?: string; turn?: OpenTurn; ended: Set<string | undefined>; lastText?: number;
  gap?: boolean;
};

function followTurn(state: Participant, event: HistoryEvent, root: number | string | undefined) {
  const { type, data, turn_id: id, at } = event;
  const started = data?.phase === "started";
  if (type === "agent.turn" && !started) {
    state.ended.add(id);
    if (state.turn?.id === id) state.turn = undefined;
    return;
  }
  if (type === "agent.output_gap") state.gap = true;
  // After a gap the server may never report the end of a turn whose start it missed.
  const call = type === "agent.tool" && root !== undefined && id && !state.gap && !state.ended.has(id);
  if (started && (type === "agent.turn" || call) && (!state.turn || state.turn.id !== id)) {
    state.turn = { id, agent: event.agent, since: Date.parse(textField(data, "started_at") ?? at), after: event };
  }
  if (type === "agent.text" || type === "message") state.lastText = event.seq;
  if (!state.turn) return;
  if (type === "agent.tool" && data?.phase === "completed") {
    if (id === state.turn.id) state.turn.since = Math.max(state.turn.since, Date.parse(textField(data, "completed_at") ?? at));
  } else if (root !== undefined) {
    // Another turn took its place.
    if (id && id !== state.turn.id) {
      state.turn = undefined;
      return;
    }
    state.turn.root = root;
  }
}

function followParticipants(events: HistoryEvent[], tools: Map<number, FeedPost>, placed: ReadonlyMap<number, number | string>) {
  const participants = new Map<HistoryEvent["role"], Participant>();
  for (const event of events) {
    const { type, role, data, at } = event;
    if (type === "conversation.status" && (terminalConversations.has(String(data?.status)) || data?.reason === "idle_stopped")) {
      for (const state of participants.values()) {
        state.turn = undefined;
        if (!terminalConversations.has(String(data?.status))) continue;
        for (const tool of state.tools) tool.toolStatus = "ended";
        state.tools = [];
      }
    }
    if (type === "user.input") {
      for (const { turn } of participants.values()) if (turn) Object.assign(turn, { after: event, root: undefined });
    }
    if (!role || !type.startsWith("agent.") && (type !== "message" || data?.from !== role)) continue;
    let state = participants.get(role);
    const generation = event.generation ?? state?.generation ?? 0;
    const tool = tools.get(event.seq);
    const running = tool && data?.phase === "started" && !tool.updates.some(update => update.data?.phase === "completed");
    if (state && generation < state.generation) {
      if (running) tool.toolStatus = "ended";
      continue;
    }
    if (!state || generation > state.generation) {
      for (const previous of state?.tools ?? []) previous.toolStatus = "ended";
      state = { generation, tools: [], ended: new Set() };
      participants.set(role, state);
    }
    if (running) {
      state.tools.push(tool);
      tool.connectionLostAt = state.lostAt;
      tool.toolStatus = state.lostAt ? "reconnecting" : undefined;
    }
    followTurn(state, event, placed.get(event.seq));
    if (type === "agent.turn" && data?.phase === "completed" &&
        event.turn_id && event.execution_id && event.generation !== undefined) {
      state.tools = state.tools.filter(pending => {
        const started = pending.event;
        const sameTurn = started.turn_id === event.turn_id && started.execution_id === event.execution_id &&
          started.generation === event.generation;
        if (sameTurn) pending.toolStatus = "ended";
        return !sameTurn;
      });
    }
    if (type === "agent.stream") {
      state.lostAt = data?.state === "reconnecting" ? at : undefined;
      for (const pending of state.tools) {
        pending.connectionLostAt = state.lostAt;
        pending.toolStatus = state.lostAt ? "reconnecting" : undefined;
      }
    }
    if (type === "agent.status" && processEnded.has(String(data?.state))) {
      for (const pending of state.tools) pending.toolStatus = "ended";
      state.tools = [];
      state.turn = undefined;
    }
  }
  return participants;
}

// Each agent has one line of its work: where its calls run, or where its next
// call goes. Before the first text or call that is a bubble of its own.
function showWork(participants: ReturnType<typeof followParticipants>, placed: ReadonlyMap<number, number | string>,
  roots: Map<number | string, FeedPost>, behind: boolean) {
  for (const [role, { turn, tools, lostAt, lastText = 0 }] of participants) {
    const live = { role, since: turn?.since ?? NaN, lost: behind || lostAt !== undefined };
    let latest: { start: number; root: FeedPost } | undefined;
    for (const tool of tools) {
      if (behind) tool.toolStatus = "reconnecting";
      const root = roots.get(placed.get(tool.seq) ?? "");
      if (!root || tool.seq <= lastText) continue;
      const start = callTimes(tool).start ?? 0;
      if (!latest || start >= latest.start) latest = { start, root };
    }
    if (latest) {
      latest.root.live = live;
      continue;
    }
    if (!turn) continue;
    const root = turn.root === undefined ? undefined : roots.get(turn.root);
    if (root) {
      root.live = live;
      continue;
    }
    const { conversation_id, seq, at } = turn.after;
    roots.set(`live:${role}`, {
      key: `${conversation_id}:live:${role}`, seq, anchored: true, hideBody: true, live,
      event: { conversation_id, seq, at, role, agent: turn.agent, type: "agent.turn", data: { phase: "started" } },
      updates: [], tools: [], thinking: [], replies: [],
    });
  }
}

// The card of a question stands for the calls that asked and closed it. A call
// that was refused has no card, so it stays.
function hideQuestionCalls(posts: Iterable<FeedPost>, roots: Map<number | string, FeedPost>,
  participants: ReturnType<typeof followParticipants>) {
  const questions = new Map<number, HistoryEvent>();
  for (const { event } of posts) {
    const question = event.type === "user.question" ? questionNumber(event.data) : undefined;
    if (question !== undefined) questions.set(question, event);
  }
  if (!questions.size) return;
  const shown = (post: FeedPost) => {
    const { data } = toolDetails(post);
    if (!/(?:^|\W|_)(?:ask_user|close_question|request_merge)$/.test(textField(data, "name") ?? "")) return false;
    // TestTheFeedKnowsTheCallsOfItsCards keeps V1 to these phrases.
    const number = /^(?:Question #(\d+) is (?:open|closed)\.|Merge request (?:!\d+ is )?#(\d+)(?:\.| is not watched))/.exec(textField(data, "output") ?? "")?.slice(1).find(Boolean);
    const card = number === undefined ? undefined : questions.get(Number(number));
    if (!card) return false;
    // If the call's bubble disappears, Thinking follows its card.
    const turn = participants.get(post.event.role)?.turn;
    if (turn && turn.id === post.event.turn_id && card.seq > turn.after.seq) turn.after = card;
    return true;
  };
  for (const [id, post] of roots) {
    if (!post.anchored) {
      if (post.event.type === "agent.tool" && shown(post)) roots.delete(id);
      continue;
    }
    const tools = post.tools.filter(tool => !shown(tool));
    if (tools.length === post.tools.length) continue;
    post.tools = tools;
    if (post.hideBody && !tools.length && !post.thinking.length && !post.replies.length && !post.outcome) roots.delete(id);
  }
}

// A restart shows its instructions only when they differ from the last ones the
// loaded history knows for the same role, or when it knows none.
function showInstructions(rows: Iterable<FeedPost>) {
  const known = new Map<HistoryEvent["role"], string>();
  for (const post of rows) {
    const { type, role, data } = post.event;
    const text = type === "agent.process" ? textField(data, "instructions") : undefined;
    if (!text) continue;
    if (!isRestart(post.event) || known.get(role) !== text) post.instructions = text;
    known.set(role, text);
  }
}

export function projectFeed(events: HistoryEvent[], anchors: HistoryAnchor[] = [], pages: ReadonlyMap<number, HistoryPageEdges> = new Map(),
  // Only show current work for an active sandbox outside a historical window.
  live: boolean | "reconnecting" = true, receivedAt?: ReadonlyMap<number, number>): FeedPost[] {
  const rows = new Map(buildHistoryRows(events).filter(row => isRenderable(row.event)).map(row => [row.event.seq, postFor(row)]));
  showInstructions(rows.values());
  const references = new Map(anchors.map(anchor => [anchor.seq, anchor]));
  const tools = new Map<number, FeedPost>();
  const invocations = new Map<string, FeedPost>();
  for (const post of rows.values()) {
    const { event } = post;
    if (event.type !== "agent.tool" || event.data?.phase !== "started") continue;
    tools.set(event.seq, post);
    const { tool_invocation_ref: reference, tool_start_seq: original } = event.placement ?? {};
    if (reference && (!original || original === event.seq) && !invocations.has(reference)) {
      invocations.set(reference, post);
    }
  }

  const roots = new Map<number | string, FeedPost>();
  const placed = new Map<number, number | string>();
  const plans = new Map<string, FeedPost>();
  const inheritedRoot = inheritedRoots(pages);
  function rootFor(post: FeedPost, seq: number, inheritedGroup?: string) {
    const id = inheritedGroup ?? seq;
    const existing = roots.get(id);
    if (existing) return existing;
    const root = inheritedGroup === undefined ? rows.get(seq) : undefined;
    const reference = references.get(seq);
    const group: FeedPost = {
      ...(root ?? post),
      key: `${post.event.conversation_id}:anchor:${id}`,
      seq,
      anchored: true,
      continuation: !root,
      hideBody: !root || root.event.type === "agent.tool",
      event: root?.event ?? {
        ...post.event, role: reference?.role ?? post.event.role,
        agent: reference?.role && reference.role !== post.event.role ? undefined : post.event.agent,
      },
      tools: [],
      thinking: [],
      replies: [],
    };
    roots.set(id, group);
    return group;
  }

  for (const post of rows.values()) {
    const { event } = post;
    const { placement, type, seq } = event;
    if (type === "agent.tool") {
      const original = placement?.tool_start_seq ? tools.get(placement.tool_start_seq) : undefined;
      const reference = placement?.tool_invocation_ref;
      const matched = reference && event.data?.phase === "completed" ? invocations.get(reference) : undefined;
      const start = original ?? matched;
      if (start && start.seq < seq) {
        start.updates.push(event);
        if (event.data?.phase === "completed") start.receivedAt = receivedAt?.get(seq);
        continue;
      }
    }
    if (type === "agent.todo") {
      const key = JSON.stringify([event.role, event.generation, event.turn_id]);
      const previous = plans.get(key);
      if (previous) {
        previous.event = { ...previous.event, data: event.data };
        previous.updatedAt = event.at;
        continue;
      }
      plans.set(key, post);
    }
    const inherited = inheritedRoot(event);
    const group = inherited && "group" in inherited ? inherited.group : undefined;
    const anchorSeq = inherited && "seq" in inherited ? inherited.seq : placement?.anchor_seq;
    const part = inherited ? placement?.child_part : placement?.part;
    if (group !== undefined || anchorSeq && placement?.anchor_kind !== "standalone") {
      const anchor = rootFor(post, anchorSeq ?? seq, group);
      placed.set(seq, group ?? anchorSeq ?? seq);
      if (type === "agent.tool") {
        if (part === "tool_result") {
          post.continuation = true;
          if (placement?.tool_start_seq) post.key = `${event.conversation_id}:${placement.tool_start_seq}`;
        }
        anchor.tools.push(post);
      }
      else if (part === "outcome") anchor.outcome = event;
      else if (part === "thinking") anchor.thinking.push(post);
      else if (seq !== anchorSeq) anchor.replies.push(post);
      continue;
    }
    if (placement?.part === "continuation") post.continuation = true;
    roots.set(seq, post);
  }
  const participants = followParticipants(events, tools, placed);
  hideQuestionCalls(rows.values(), roots, participants);
  if (live) showWork(participants, placed, roots, live === "reconnecting");
  return Array.from(roots.values()).sort((a, b) => a.seq - b.seq);
}

export function filterFeed(roots: FeedPost[], hidden: ReadonlySet<HistorySource>): FeedPost[] {
  const visible = (event: HistoryEvent) => !hidden.has(historySource(event) ?? "system") &&
    (event.type !== "agent.tool" || !hidden.has("tools"));
  return roots.flatMap(post => {
    const tools = post.tools.filter(tool => visible(tool.event));
    const thinking = post.thinking.filter(entry => visible(entry.event));
    const replies = post.replies.filter(reply => visible(reply.event));
    const outcome = post.outcome && visible(post.outcome) ? post.outcome : undefined;
    const hideBody = post.hideBody || !visible(post.event);
    // Without the calls the line would say that the agent thinks while one runs.
    const live = post.live && !hidden.has("tools") && !hidden.has(post.live.role ?? "system") ? post.live : undefined;
    if (!live && hideBody && !tools.length && !thinking.length && !replies.length && !outcome) return [];
    if (hideBody === Boolean(post.hideBody) && outcome === post.outcome && live === post.live && tools.length === post.tools.length &&
        thinking.length === post.thinking.length && replies.length === post.replies.length) return [post];
    return [{ ...post, hideBody, tools, thinking, replies, outcome, live }];
  });
}

export function answersQuestion(question: FeedPost, answer: FeedPost) {
  if (!answer.cell || answer.cell.update || answer.hideBody || question.event.conversation_id !== answer.event.conversation_id ||
      questionNumber(question.event.data) !== answer.cell.number) return false;
  const last = question.updates.at(-1) ?? question.event;
  const message = textField(last.data, "message_id");
  return !message || message === textField(answer.event.data, "message_id");
}
