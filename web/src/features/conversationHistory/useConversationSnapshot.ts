import { useMemo, useState } from "react";
import { api } from "../../api";
import { useProtectedRead } from "../auth/useProtectedRead";
import { numberField } from "./rows";
import type { AgentContext, ConversationSnapshot, HistoryEvent } from "./types";

const processStates = new Set(["starting", "restarting", "exited", "unavailable", "idle"]);

export function applyAgentContext(snapshot: ConversationSnapshot, events: HistoryEvent[]) {
  const participants = snapshot.participants.map(participant => {
    let context = participant.context;
    let generation = participant.generation;
    for (const event of events) {
      if (event.conversation_id !== snapshot.id || event.seq <= snapshot.state_seq || event.role !== participant.role ||
        event.generation === undefined || event.generation < generation) continue;
      if (event.generation > generation) {
        generation = event.generation;
        context = undefined;
      }
      if (generation !== participant.generation || event.type !== "agent.context" ||
        (participant.execution_id && event.execution_id !== participant.execution_id)) continue;
      const data = event.data;
      const used = numberField(data, "used");
      if (used === undefined) continue;
      const percentage_base = data?.percentage_base;
      context = {
        used,
        limit: numberField(data, "limit"),
        window: numberField(data, "window"),
        threshold: numberField(data, "threshold"),
        percentage_base: percentage_base === "threshold" || percentage_base === "window" ? percentage_base : undefined,
      };
    }
    return { ...participant, context };
  });
  return { ...snapshot, participants };
}

export function contextMeasurement(context: AgentContext | undefined) {
  if (!context || !Number.isFinite(context.used) || context.used < 0) return;
  const base = context.limit ?? (context.percentage_base === "threshold" ? context.threshold : context.window);
  return base && Number.isFinite(base) && base > 0
    ? { used: context.used, base, percentage: Math.floor(context.used / base * 100) }
    : { used: context.used, base: undefined, percentage: undefined };
}

export function useConversationSnapshot(id: string | undefined, sandbox: string, events: HistoryEvent[] | undefined, connections: number) {
  const [saved, setSaved] = useState<ConversationSnapshot>();
  const snapshot = saved?.id === id && saved?.session_id === sandbox ? saved : undefined;
  const materialSeq = useMemo(() => events?.filter(event => event.type === "agent.process" || event.type === "conversation.status" ||
    event.type === "agent.status" && processStates.has(String(event.data?.state))).at(-1)?.seq ?? 0, [events]);

  useProtectedRead(() => {
    if (!id) return;
    const controller = new AbortController();
    void api.conversationSnapshot(id, controller.signal).then(({ conversation }) => {
      if (controller.signal.aborted || conversation?.id !== id || conversation.session_id !== sandbox) return;
      setSaved(previous => previous?.id === id && previous.state_seq > conversation.state_seq ? previous : conversation);
    }, () => {});
    return () => controller.abort();
  }, [id, sandbox, connections, materialSeq]);

  return useMemo(() => snapshot ? applyAgentContext(snapshot, events ?? []) : undefined, [snapshot, events]);
}
