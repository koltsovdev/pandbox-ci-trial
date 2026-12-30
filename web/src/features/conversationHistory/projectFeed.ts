import { buildHistoryRows, historySource, isRestart, questionNumber, textField, toolDetails, type HistoryRow } from "./rows";
import type { HistorySource } from "./messageFilterCategories";
import { inheritedRoots } from "./historyAnchors";
import { matchPendingSends, type PendingSend } from "./outbox";
import type { HistoryAnchor, HistoryEvent, HistoryPageEdges } from "./types";

export type FeedPost = HistoryRow & {
  seq: number;
  anchored?: boolean;
  continuation?: boolean;
  hideBody?: boolean;
  outcome?: HistoryEvent;
  tools: FeedPost[];
  thinking: FeedPost[];
  replies: FeedPost[];
  toolStatus?: "ended" | "reconnecting";
  connectionLostAt?: string;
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
  return { ...row, seq: row.event.seq, tools: [], thinking: [], replies: [] };
}

function annotateRunningTools(events: HistoryEvent[], tools: Map<number, FeedPost>) {
  const participants = new Map<HistoryEvent["role"], {
    generation: number; tools: FeedPost[]; lostAt?: string;
  }>();
  for (const event of events) {
    const { type, role, data, at } = event;
    if (type === "conversation.status" && terminalConversations.has(String(data?.status))) {
      for (const state of participants.values()) {
        for (const tool of state.tools) tool.toolStatus = "ended";
        state.tools = [];
      }
    }
    if (!role || !type.startsWith("agent.")) continue;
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
      state = { generation, tools: [] };
      participants.set(role, state);
    }
    if (running) {
      state.tools.push(tool);
      tool.connectionLostAt = state.lostAt;
      tool.toolStatus = state.lostAt ? "reconnecting" : undefined;
    }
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
    }
  }
}

// The card of a question stands for the calls that asked and closed it. A call
// that was refused has no card, so it stays.
function hideQuestionCalls(posts: Iterable<FeedPost>, roots: Map<number | string, FeedPost>) {
  const questions = new Set<number>();
  for (const { event } of posts) {
    const question = event.type === "user.question" ? questionNumber(event.data) : undefined;
    if (question !== undefined) questions.add(question);
  }
  if (!questions.size) return;
  const shown = (post: FeedPost) => {
    const { data } = toolDetails(post);
    if (!/(?:^|\W|_)(?:ask_user|close_question|request_merge)$/.test(textField(data, "name") ?? "")) return false;
    // TestTheFeedKnowsTheCallsOfItsCards keeps V1 to these phrases.
    const number = /^(?:Question #(\d+) is (?:open|closed)\.|Merge request (?:!\d+ is )?#(\d+)(?:\.| is not watched))/.exec(textField(data, "output") ?? "")?.slice(1).find(Boolean);
    return number !== undefined && questions.has(Number(number));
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

export function projectFeed(events: HistoryEvent[], anchors: HistoryAnchor[] = [], pages: ReadonlyMap<number, HistoryPageEdges> = new Map()): FeedPost[] {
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
  annotateRunningTools(events, tools);
  hideQuestionCalls(rows.values(), roots);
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
    if (hideBody && !tools.length && !thinking.length && !replies.length && !outcome) return [];
    if (hideBody === Boolean(post.hideBody) && outcome === post.outcome && tools.length === post.tools.length &&
        thinking.length === post.thinking.length && replies.length === post.replies.length) return [post];
    return [{ ...post, hideBody, tools, thinking, replies, outcome }];
  });
}
