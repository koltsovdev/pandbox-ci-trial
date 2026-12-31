import { useCallback, useEffect, useMemo, useRef, useState, type Dispatch, type SetStateAction } from "react";
import { api, APIError, type QuestionAction, type QuestionActionResponse } from "../../api";
import { newIdentity } from "../../identity";
import { answerProblem, isUnconfirmed } from "./answers";
import { actionAnswer, decisionFailure, decisionProblem, isMerge, isWaiting, mergeAction, waitingLabel, type OpenCard } from "./mergeDecision";
import { keyOf, matchesAnswer, undoFailedMessage, type AnswerError, type CardList, type HeldAnswer, type PendingCard, type QuestionAnswer, type QuestionState } from "./questionsContext";

// `listed`: the list already knows the decision, so what it says about other cards is newer.
type TrackedAnswer = HeldAnswer & { undoFailed?: boolean; listed?: boolean } & (
  | { remote?: false; key: string; actionId?: string; retry?: boolean; fromList?: boolean }
  | { remote: true; actionId: string; key?: never; retry?: never }
);
type LocalAnswer = Extract<TrackedAnswer, { remote?: false }>;

// A retry is only the same decision on the same commit and target.
function sameAttempt(previous: LocalAnswer, answer: QuestionAnswer, revision?: Pick<QuestionAction, "sha" | "target_branch">) {
  if (previous.answer.choice !== answer.choice || previous.answer.text !== answer.text) return false;
  if (!isMerge(previous.question)) return !revision;
  const { sha, target_branch } = previous.question.merge;
  return revision?.sha === sha && revision.target_branch === target_branch;
}

export const cardOrder = (a: OpenCard, b: OpenCard) =>
  Number(b.blocks_task) - Number(a.blocks_task) || Date.parse(a.asked_at) - Date.parse(b.asked_at);

// Convert the server's remaining time to a local monotonic deadline.
export function deadline(action: QuestionAction, serverTime: string) {
  if (action.state !== "pending" || !action.can_undo || !action.undo_until || isWaiting(action)) return;
  return performance.now() + (Date.parse(action.undo_until) - Date.parse(serverTime));
}

export function useQuestionAnswers(list: CardList | undefined, setList: Dispatch<SetStateAction<CardList | undefined>>,
  drafts: QuestionState["drafts"], setErrors: Dispatch<SetStateAction<ReadonlyMap<string, AnswerError>>>,
  invalidate: () => void, reload: () => void) {
  const active = useRef(new Map<string, TrackedAnswer>());
  const [tracked, setTracked] = useState<TrackedAnswer[]>([]);
  const local = useMemo(() => tracked.filter(item => !item.remote), [tracked]);
  const [sentAction, setSentAction] = useState<QuestionAction>();
  const uncertain = useRef(new Map<string, LocalAnswer>());
  const applied = useRef(new Set<string>());
  const observed = useRef(new Map<string, PendingCard>());

  const change = useCallback((id: string, entry?: TrackedAnswer) => {
    if (entry) active.current.set(id, entry);
    else active.current.delete(id);
    setTracked([...active.current.values()]);
  }, []);

  const restore = useCallback((question: OpenCard, action: QuestionAction) => {
    const id = keyOf(question);
    if (action.action_id) {
      if (applied.current.has(action.action_id)) return;
      applied.current.add(action.action_id);
      setSentAction(sent => sent?.action_id === action.action_id ? undefined : sent);
    }
    uncertain.current.delete(id);
    const draft = drafts.get(id);
    drafts.set(id, { choice: 0, text: draft.text || action.text || "" });
    setErrors(previous => {
      const next = new Map(previous);
      if (action.kind === "merge_decision" && action.reason_code === "decision_expired") return next.delete(id) ? next : previous;
      if (action.kind === "merge_decision" && action.state === "failed") return next.set(id, {
        message: decisionFailure(action, isMerge(question) ? question.merge.host : undefined), unconfirmed: action.reason_code === "outcome_unconfirmed",
      });
      if (action.state === "failed") return next.set(id, { message: action.reason || "The answer was not sent.", unconfirmed: false });
      return next.delete(id) ? next : previous;
    });
  }, [drafts, setErrors]);

  // The list can arrive before or after a lost POST response. Never resubmit the answer.
  const trackPending = useCallback(({ action, until, ...question }: PendingCard) => {
    const id = keyOf(question);
    if (active.current.has(id) || (until === undefined && !isWaiting(action))) return;
    setSentAction(undefined);
    const attempt = uncertain.current.get(id);
    const answer = actionAnswer(action);
    if (attempt && sameAttempt(attempt, answer, isMerge(question) ? action : undefined)) {
      uncertain.current.delete(id);
      change(id, { ...attempt, actionId: action.action_id, until, retry: false, fromList: true, listed: true });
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
        setSentAction(sent => sent?.action_id === action.action_id ? undefined : sent);
      }
      uncertain.current.delete(id);
    }
    for (const question of next.open) {
      const id = keyOf(question);
      const action = question.last_action;
      // The list may confirm Undo before the request returns. Allow a new answer immediately.
      if (action?.action_id && action.action_id === active.current.get(id)?.actionId) change(id);
      if (action && (action.state === "cancelled" || action.state === "failed")) restore(question, action);
    }
    for (const [id, entry] of active.current) {
      const pending = observed.current.get(id);
      if (pending && pending.action.state !== "pending") {
        // The list can establish that Undo was too late before its response arrives.
        if (entry.undoing && entry.actionId === pending.action.action_id) setSentAction(pending.action);
        change(id);
      } else if (entry.actionId && pending?.action.action_id === entry.actionId) {
        change(id, { ...entry, until: pending.until, listed: true });
      } else if (pending && (entry.actionId || (isWaiting(pending.action) && !entry.undoing))) {
        // A different action took over, or the list reached the waiting phase before the
        // original POST returned. Adopt the listed action by ID and ignore a late response.
        change(id);
      } else if (!entry.undoing) {
        const open = next.open.find(item => keyOf(item) === id);
        const last = open?.last_action;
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
    const { state } = action;
    const inProgress = state === "pending" || state === "executing" || state === "checking";
    if (inProgress && action.action_id && applied.current.has(action.action_id)) return;
    if (known && known.action.action_id !== action.action_id) {
      reload();
      return;
    }
    invalidate();
    const until = deadline(action, server_time);
    const pending: PendingCard | undefined = inProgress && action.action_id && action.undo_until
      ? { ...question, action: { ...action, state, action_id: action.action_id, undo_until: action.undo_until },
          // Neither a slow acknowledgement nor a key replay extends the window.
          until: known && until !== undefined ? Math.min(known.until ?? 0, until) : until } : undefined;
    if (pending) observed.current.set(id, pending);
    else observed.current.delete(id);
    const ended = action.reason_code === "room_closed" || action.reason_code === "question_withdrawn";
    const returns = action.state === "cancelled" || (action.state === "failed" && !ended);
    if (returns) restore(question, { ...action, text: action.text ?? answer.text });
    const draft = drafts.get(id);
    if (action.state === "executed" && matchesAnswer(draft, answer)) drafts.clear(id);
    setList(previous => {
      if (!previous) return previous;
      const open = previous.open.filter(item => keyOf(item) !== id);
      const waiting = previous.pending.filter(item => keyOf(item) !== id);
      if (pending) waiting.push(pending);
      if (returns && !previous.closed.some(item => keyOf(item) === id)) {
        // The server breaks ties between questions by number. Leave all other cards in their original order.
        const at = open.findIndex(other => (cardOrder(question, other) || Number(isMerge(question)) - Number(isMerge(other)) || question.number - other.number) < 0);
        open.splice(at < 0 ? open.length : at, 0, { ...question, last_action: action });
      }
      waiting.sort((a, b) => (a.action.undo_until ?? "").localeCompare(b.action.undo_until ?? "") || a.action.action_id.localeCompare(b.action.action_id));
      return { ...previous, open, pending: waiting };
    });
    if (!pending) reload();
    return pending;
  }, [invalidate, reload, restore, setList]);

  const send = useCallback(async function send(question: OpenCard, answer: QuestionAnswer) {
    const id = keyOf(question);
    if (active.current.has(id)) return;
    const previous = uncertain.current.get(id);
    const retry = previous && sameAttempt(previous, answer, isMerge(question) ? question.merge : undefined);
    const key = retry ? previous.key : newIdentity();
    if (retry) setErrors(previous => {
      if (!previous.has(id)) return previous;
      const next = new Map(previous);
      next.delete(id);
      return next;
    });
    uncertain.current.delete(id);
    setSentAction(undefined);
    change(id, { question, answer, key, retry });
    try {
      const response = isMerge(question)
        ? await api.decideMergeRequest(question.conversation_id, question.number, {
          action: mergeAction(answer.choice), sha: question.merge.sha, target_branch: question.merge.target_branch, text: answer.text,
        }, key)
        : await api.answerQuestion(question.conversation_id, question.number, answer, key);
      const current = active.current.get(id);
      if (current?.key !== key) return;
      const actionId = response.action.action_id;
      if (actionId && applied.current.has(actionId)) {
        change(id);
        return;
      }
      const pending = apply(current, response);
      change(id, pending?.action.state === "pending" ? { ...current, actionId, until: pending.until, retry: false } : undefined);
    } catch (reason) {
      const current = active.current.get(id);
      if (current?.key !== key || current.undoing) return;
      change(id);
      if (reason instanceof APIError && reason.code === "decision_in_progress" && reason.body.action && reason.body.server_time) {
        if (isMerge(question)) drafts.set(id, { choice: 0, text: drafts.get(id).text });
        const pending = apply(current, reason.body as QuestionActionResponse);
        if (pending) trackPending(pending);
        return;
      }
      const unconfirmed = isUnconfirmed(reason);
      if (unconfirmed) uncertain.current.set(id, current);
      const message = isMerge(question) ? decisionProblem(reason, question.merge.host) : answerProblem(reason);
      const error: AnswerError = { message, unconfirmed };
      if (unconfirmed && isMerge(question)) {
        const { sha, target_branch } = question.merge;
        // A check can only replay this exact request, never a later card or an edited comment.
        error.check = { sha, target_branch, answer, retry: () => {
          if (uncertain.current.get(id) === current) void send(question, answer);
        } };
      }
      setErrors(previous => new Map(previous).set(id, error));
      const pending = observed.current.get(id);
      if (pending) trackPending(pending);
      reload();
    }
  }, [apply, change, drafts, reload, setErrors, trackPending]);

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
        const cancel = isMerge(question) ? api.undoMergeDecision : api.undoQuestion;
        const byKey = cancel(question.conversation_id, question.number, current.key);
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
        change(id, pending?.action.state === "pending" ? { ...latest, actionId: pending.action.action_id, until: undefined, undoing: false } : undefined);
        const { state } = response.action;
        if (state !== "cancelled" && state !== "failed") setSentAction(response.action);
      } else {
        change(id, { ...latest, undoing: false, undoFailed: true });
        reload();
      }
    }
  }, [apply, change, reload]);

  // Refresh at the end of the timed Undo window. Delivery belongs to the server.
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

  // A host retry has no client deadline. Keep its Undo bound to this exact
  // action, separate from the latest timed answer and its keyboard shortcut.
  const waiting = useMemo(() => {
    const entries = new Map(tracked.map(entry => [keyOf(entry.question), entry]));
    return (list?.pending ?? []).flatMap(question => {
      if (!isMerge(question) || !isWaiting(question.action)) return [];
      const key = keyOf(question);
      const entry = entries.get(key);
      if (!entry || entry.actionId !== question.action.action_id) return [];
      return [{ key, actionId: entry.actionId, title: question.question, status: waitingLabel(question.merge.host),
        undoing: entry.undoing, undoFailed: entry.undoFailed, undo: () => undo(entry) }];
    });
  }, [list, tracked, undo]);

  // A missed stream event must not leave a finished decision on screen indefinitely.
  const hasWaiting = waiting.length > 0;
  useEffect(() => {
    if (!hasWaiting) return;
    const refresh = () => { if (document.visibilityState === "visible") reload(); };
    const timer = window.setInterval(refresh, 60_000);
    document.addEventListener("visibilitychange", refresh);
    return () => {
      window.clearInterval(timer);
      document.removeEventListener("visibilitychange", refresh);
    };
  }, [hasWaiting, reload]);

  // Compare server deadlines, not the order in which requests completed.
  const deadlines = new Map(list?.pending.map(item => [item.action.action_id, Date.parse(item.action.undo_until)]));
  const order = (item: TrackedAnswer) => item.actionId ? deadlines.get(item.actionId) ?? 0 : Infinity;
  const now = performance.now();
  const timed = tracked.filter(item => {
    if (item.actionId && item.until === undefined) return false;
    return item.undoing || (!item.retry && (!item.actionId || (item.until ?? 0) > now));
  });
  const held = timed.sort((a, b) => order(a) - order(b)).at(-1);
  const undoProblem = sentAction?.kind === "merge_decision" ? "Too late to undo. The decision was already sent."
    : sentAction ? "Too late to undo. Your answer was already sent."
    : held?.undoFailed ? undoFailedMessage : undefined;
  const lateUndoKey = sentAction?.kind === "merge_decision" ? keyOf(sentAction) : undefined;
  const submitted = (id: string) => {
    const action = observed.current.get(id)?.action;
    const answer = action ? actionAnswer(action) : (active.current.get(id) ?? uncertain.current.get(id))?.answer;
    return { answer, acknowledged: Boolean(action) };
  };
  return { local, held, waiting, count: timed.length, send, undo, undoProblem, lateUndoKey, reconcile, submitted };
}
