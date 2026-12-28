import { useCallback, useEffect, useMemo, useRef, useState, type Dispatch, type SetStateAction } from "react";
import { api, APIError, type Question, type QuestionAction, type QuestionActionResponse } from "../../api";
import { newIdentity } from "../../identity";
import { answerProblem, isUnconfirmed } from "./answers";
import { isMerge, type OpenCard } from "./mergeDecision";
import { keyOf, type AnswerError, type CardList, type HeldAnswer, type PendingCard, type QuestionAnswer, type QuestionState } from "./questionsContext";

type TrackedAnswer = HeldAnswer & { question: Question; undoFailed?: boolean } & (
  | { remote?: false; key: string; actionId?: string; retry?: boolean; fromList?: boolean }
  | { remote: true; actionId: string; key?: never; retry?: never }
);
type LocalAnswer = Extract<TrackedAnswer, { remote?: false }>;

export const cardOrder = (a: OpenCard, b: OpenCard) =>
  Number(b.blocks_task) - Number(a.blocks_task) || Date.parse(a.asked_at) - Date.parse(b.asked_at);

// Convert the server's remaining time to a local monotonic deadline.
export function deadline(action: QuestionAction, serverTime: string) {
  if (!action.can_undo || !action.undo_until) return;
  return performance.now() + (Date.parse(action.undo_until) - Date.parse(serverTime));
}

export function useQuestionAnswers(list: CardList | undefined, setList: Dispatch<SetStateAction<CardList | undefined>>,
  drafts: QuestionState["drafts"], setErrors: Dispatch<SetStateAction<ReadonlyMap<string, AnswerError>>>,
  invalidate: () => void, reload: () => void) {
  const active = useRef(new Map<string, TrackedAnswer>());
  const [tracked, setTracked] = useState<TrackedAnswer[]>([]);
  const local = useMemo(() => tracked.filter(item => !item.remote), [tracked]);
  const [sentAction, setSentAction] = useState<string>();
  const uncertain = useRef(new Map<string, LocalAnswer>());
  const applied = useRef(new Set<string>());
  const observed = useRef(new Map<string, PendingCard>());

  const change = useCallback((id: string, entry?: TrackedAnswer) => {
    if (entry) active.current.set(id, entry);
    else active.current.delete(id);
    setTracked([...active.current.values()]);
  }, []);

  const restore = useCallback((id: string, action: QuestionAction) => {
    if (action.action_id) {
      if (applied.current.has(action.action_id)) return;
      applied.current.add(action.action_id);
      setSentAction(sent => sent === action.action_id ? undefined : sent);
    }
    uncertain.current.delete(id);
    const draft = drafts.get(id);
    drafts.set(id, { choice: 0, text: draft.text || action.text || "" });
    setErrors(previous => {
      const next = new Map(previous);
      if (action.state === "failed") return next.set(id, { message: action.reason || "The answer was not sent.", unconfirmed: false });
      return next.delete(id) ? next : previous;
    });
  }, [drafts, setErrors]);

  // The list can arrive before or after a lost POST response. Never resubmit the answer.
  const trackPending = useCallback(({ action, until, ...question }: PendingCard) => {
    const id = keyOf(question);
    if (active.current.has(id) || action.kind !== "answer" || !action.can_undo) return;
    setSentAction(undefined);
    const attempt = uncertain.current.get(id);
    const answer = { choice: action.choice ?? 0, text: action.text ?? "" };
    if (attempt && attempt.answer.choice === answer.choice && attempt.answer.text === answer.text) {
      uncertain.current.delete(id);
      change(id, { ...attempt, actionId: action.action_id, until, retry: false, fromList: true });
      setErrors(previous => {
        const next = new Map(previous);
        next.delete(id);
        return next;
      });
    } else {
      change(id, { remote: true, question, answer, actionId: action.action_id, until });
    }
  }, [change, setErrors]);

  function reconcile(next: CardList) {
    observed.current = new Map(next.pending.map(item => [keyOf(item), item]));
    for (const question of next.closed) {
      const id = keyOf(question);
      const action = question.last_action;
      if (action?.state === "failed" && action.action_id) {
        applied.current.add(action.action_id);
        setSentAction(sent => sent === action.action_id ? undefined : sent);
      }
      uncertain.current.delete(id);
    }
    for (const question of next.open) {
      if (isMerge(question)) continue;
      const id = keyOf(question);
      const action = question.last_action;
      // The list may confirm Undo before the request returns. Allow a new answer immediately.
      if (action?.action_id && action.action_id === active.current.get(id)?.actionId) change(id);
      if (action && (action.state === "cancelled" || action.state === "failed")) restore(id, action);
    }
    for (const [id, entry] of active.current) {
      const pending = observed.current.get(id);
      if (entry.actionId && pending?.action.action_id === entry.actionId) {
        change(id, { ...entry, until: pending.until });
      } else if (entry.actionId && pending) {
        // Another action has taken over the same question, even if Undo is still in flight.
        change(id);
      } else if (!entry.undoing) {
        const open = next.open.find(item => keyOf(item) === id);
        const last = open && !isMerge(open) ? open.last_action : undefined;
        const before = entry.question.last_action;
        const confirmed = last?.state === "cancelled" && (!before || before.action_id !== last.action_id);
        if (entry.actionId || (entry.undoFailed && confirmed) || next.closed.some(item => keyOf(item) === id)) change(id);
      }
    }
    for (const item of next.pending) trackPending(item);
  }

  // A write can complete before the workspace event. Publish its result now
  // and fence off all reads that started before this response.
  const apply = useCallback(({ question, answer }: TrackedAnswer, { action, server_time }: QuestionActionResponse) => {
    const id = keyOf(question);
    const known = observed.current.get(id);
    if (action.state === "pending" && action.action_id && applied.current.has(action.action_id)) return;
    if (known && known.action.action_id !== action.action_id) {
      reload();
      return;
    }
    invalidate();
    const until = deadline(action, server_time);
    const pending: PendingCard | undefined = action.state === "pending" && action.action_id && action.undo_until
      ? { ...question, action: { ...action, state: "pending", action_id: action.action_id, undo_until: action.undo_until },
          // Neither a slow acknowledgement nor a key replay extends the window.
          until: known && until !== undefined ? Math.min(known.until ?? 0, until) : until } : undefined;
    if (pending) observed.current.set(id, pending);
    else observed.current.delete(id);
    const ended = action.reason_code === "room_closed" || action.reason_code === "question_withdrawn";
    const returns = action.state === "cancelled" || (action.state === "failed" && !ended);
    if (returns) restore(id, { ...action, text: action.text ?? answer.text });
    const draft = drafts.get(id);
    if (action.state === "executed" && draft.choice === answer.choice && draft.text.trim() === answer.text) drafts.clear(id);
    setList(previous => {
      if (!previous) return previous;
      const open = previous.open.filter(item => keyOf(item) !== id);
      const waiting = previous.pending.filter(item => keyOf(item) !== id);
      if (pending) waiting.push(pending);
      if (returns && !previous.closed.some(item => keyOf(item) === id)) {
        // The server breaks ties between questions by number. Leave all other cards in their original order.
        const at = open.findIndex(other => (cardOrder(question, other) || (isMerge(other) ? -1 : question.number - other.number)) < 0);
        open.splice(at < 0 ? open.length : at, 0, { ...question, last_action: action });
      }
      waiting.sort((a, b) => (a.action.undo_until ?? "").localeCompare(b.action.undo_until ?? "") || a.action.action_id.localeCompare(b.action.action_id));
      return { ...previous, open, pending: waiting };
    });
    if (!pending) reload();
    return pending;
  }, [invalidate, reload, restore, setList]);

  const send = useCallback(async (question: Question, answer: QuestionAnswer) => {
    const id = keyOf(question);
    if (active.current.has(id)) return;
    const previous = uncertain.current.get(id);
    const retry = previous?.answer.choice === answer.choice && previous.answer.text === answer.text;
    const key = retry ? previous.key : newIdentity();
    uncertain.current.delete(id);
    setSentAction(undefined);
    change(id, { question, answer, key, retry });
    try {
      const response = await api.answerQuestion(question.conversation_id, question.number, answer, key);
      const current = active.current.get(id);
      if (current?.key !== key) return;
      const actionId = response.action.action_id;
      if (actionId && applied.current.has(actionId)) {
        change(id);
        return;
      }
      const pending = apply(current, response);
      change(id, pending ? { ...current, actionId, until: pending.until, retry: false } : undefined);
    } catch (reason) {
      const current = active.current.get(id);
      if (current?.key !== key || current.undoing) return;
      change(id);
      if (reason instanceof APIError && reason.code === "decision_in_progress") {
        const pending = apply(current, reason.body as QuestionActionResponse);
        if (pending) trackPending(pending);
        return;
      }
      const unconfirmed = isUnconfirmed(reason);
      if (unconfirmed) uncertain.current.set(id, current);
      setErrors(previous => new Map(previous).set(id, { message: answerProblem(reason), unconfirmed }));
      const pending = observed.current.get(id);
      if (pending) trackPending(pending);
      reload();
    }
  }, [apply, change, reload, setErrors, trackPending]);

  const undo = useCallback(async (entry: TrackedAnswer) => {
    const { question } = entry;
    const id = keyOf(question);
    const matching = () => {
      const latest = active.current.get(id);
      if (entry.remote) return latest?.remote && latest.actionId === entry.actionId ? latest : undefined;
      return latest?.key === entry.key ? latest : undefined;
    };
    const current = matching();
    if (!current || current.undoing) return;
    change(id, { ...current, undoing: true, undoFailed: false });
    setSentAction(undefined);
    try {
      let response: QuestionActionResponse;
      if (current.remote) {
        response = await api.undoQuestionAction(question.conversation_id, current.actionId);
      } else {
        const byKey = api.undoQuestion(question.conversation_id, question.number, current.key);
        if (current.fromList && current.actionId) {
          // Fence off a delayed POST, but only the displayed action can confirm Undo.
          void byKey.catch(() => {});
          response = await api.undoQuestionAction(question.conversation_id, current.actionId);
        } else response = await byKey;
      }
      // The answer POST can itself confirm cancellation and free the card for a new answer.
      if (!matching() || response.action.state !== "cancelled") return;
      change(id);
      apply(current, response);
      return question;
    } catch (reason) {
      const latest = matching();
      if (!latest) return;
      if (reason instanceof APIError && reason.code === "undo_expired") {
        const response = reason.body as QuestionActionResponse;
        const pending = apply(current, response);
        change(id, pending ? { ...latest, actionId: pending.action.action_id, until: undefined, undoing: false } : undefined);
        setSentAction(response.action.state === "executed" ? response.action.action_id : undefined);
      } else {
        change(id, { ...latest, undoing: false, undoFailed: true });
        reload();
      }
    }
  }, [apply, change, reload]);

  // Only refresh the list at expiry. Delivery belongs to the server.
  const [tick, setTick] = useState(0);
  useEffect(() => {
    const now = performance.now();
    const next = list?.pending.find(item => item.until && item.until > now);
    if (!next?.until) return;
    const timer = window.setTimeout(() => {
      setTick(value => value + 1);
      reload();
    }, Math.ceil(next.until - now));
    return () => window.clearTimeout(timer);
  }, [list, reload, tick]);

  // Compare server deadlines, not the order in which requests completed.
  const deadlines = new Map(list?.pending.map(item => [item.action.action_id, Date.parse(item.action.undo_until)]));
  const order = (item: TrackedAnswer) => item.actionId ? deadlines.get(item.actionId) ?? 0 : Infinity;
  const now = performance.now();
  const waiting = tracked.filter(item => item.undoing || (!item.retry && (!item.actionId || (item.until ?? 0) > now)));
  const held = waiting.sort((a, b) => order(a) - order(b)).at(-1);
  const undoProblem = sentAction ? "Too late to undo. Your answer was already sent."
    : held?.undoFailed ? "Couldn’t confirm Undo. Try again." : undefined;
  return { local, held, count: waiting.length, send, undo, undoProblem, reconcile };
}
