import type { HistoryEvent } from "./types";
import type { HistorySource } from "./messageFilterCategories";

export function feedAgentLabel(role: "primary" | "peer", pair: boolean, name: string | undefined, agents: ReadonlyMap<string, string>) {
  const slot = role === "primary" ? "Primary" : "Peer";
  if (!name) return pair || role === "peer" ? `${slot} agent` : "Agent";
  const other = agents.get(role === "primary" ? "peer" : "primary");
  return pair && other === name ? `${name} (${slot})` : name;
}

export type HistoryRow = {
  key: string;
  event: HistoryEvent;
  updates: HistoryEvent[];
};

export function textField(data: HistoryEvent["data"], key: string): string | undefined {
  const value = data?.[key];
  return typeof value === "string" ? value : undefined;
}

export function numberField(data: HistoryEvent["data"], key: string): number | undefined {
  const value = data?.[key];
  return typeof value === "number" ? value : undefined;
}

export function objectField(data: HistoryEvent["data"], key: string): Record<string, unknown> | undefined {
  const value = data?.[key];
  return value && typeof value === "object" && !Array.isArray(value) ? value as Record<string, unknown> : undefined;
}

export function questionNumber(data: HistoryEvent["data"]) {
  return numberField(data, "question_id");
}

export function humanize(value: string) {
  return /^[a-z0-9]+(?:[_.][a-z0-9]+)+$/.test(value) ? value.replaceAll(/[_.]/g, " ") : value;
}

export function isMessageEvent(type: string) {
  return type === "user.input" || type === "message" || type === "sandbox.message";
}

const messageUpdates = new Set([
  "message.delivered", "message.dropped", "message.sending",
  "message.unknown", "message.requeued", "message.edited",
]);

export function isRestart(event: HistoryEvent) {
  return event.type === "agent.process" && (event.generation ?? 0) > 1;
}

/** Pandbox itself writes what became of a merge request. */
export function isPandboxInput(event: HistoryEvent) {
  return (event.type === "user.input" || event.type === "message.edited") &&
    questionNumber(event.data) !== undefined && event.data?.from_web === false;
}

export function historySource(event: HistoryEvent): HistorySource | undefined {
  if (event.type === "user.input" || event.type === "message.edited") {
    return isPandboxInput(event) ? "system" : "input";
  }
  if (event.type.startsWith("sandbox.message")) return "peers";
  if (event.type === "message" || event.type === "message.refused") {
    const from = textField(event.data, "from");
    const to = textField(event.data, "to");
    if ((from === "primary" && to === "peer") || (from === "peer" && to === "primary")) return "peers";
    if (from === "primary" || from === "peer") return from;
    return event.role;
  }
  if (["agent.text", "agent.tool", "agent.turn", "agent.todo", "agent.reasoning", "agent.compact", "agent.file.export", "user.question"].includes(event.type)) return event.role;
}

export function buildHistoryRows(events: HistoryEvent[]): HistoryRow[] {
  const rows: HistoryRow[] = [];
  const messages = new Map<string, HistoryRow>();
  const questions = new Map<string, HistoryRow>();
  for (const event of events) {
    const { data, conversation_id: conversationID, type } = event;
    const key = `${conversationID}:${event.seq}`;

    const messageID = textField(data, "message_id");
    const messageKey = `${conversationID}:message:${messageID}`;
    if (messageUpdates.has(type)) {
      // Loading older history rebuilds these rows with the original message.
      if (messageID) messages.get(messageKey)?.updates.push(event);
      continue;
    }
    if (messageID && isMessageEvent(type)) {
      const previous = messages.get(messageKey);
      if (previous) previous.updates.push(event);
      else {
        const row = { key: messageKey, event, updates: [] };
        messages.set(messageKey, row);
        rows.push(row);
      }
      continue;
    }
    const question = type === "user.question" ? questionNumber(data) : undefined;
    if (question !== undefined) {
      // One card for a question: the events that close it update it in place.
      const questionKey = `${conversationID}:question:${question}`;
      const asked = questions.get(questionKey);
      if (asked) asked.updates.push(event);
      else {
        const row = { key: questionKey, event, updates: [] };
        questions.set(questionKey, row);
        rows.push(row);
      }
      continue;
    }
    rows.push({ key, event, updates: [] });
  }
  return rows;
}

export function toolDetails(row: HistoryRow) {
  let data: HistoryEvent["data"] = {};
  let fullInput: string | undefined;
  let recoveredInput: string | undefined;
  for (const event of [row.event, ...row.updates]) {
    data = { ...data, ...event.data };
    const value = textField(event.data, "input");
    if (value !== undefined) {
      if (event.data?.input_recovered) recoveredInput = value;
      else fullInput = value;
    }
  }
  return { data, input: fullInput ?? recoveredInput };
}
