import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { api, type MergeQuestion, type QuestionList, type Session } from "../../api";
import { newIdentity } from "../../identity";
import { cardOrder, deadline, useQuestionAnswers } from "./useQuestionAnswers";
import { useQuestionReads, type QuestionSignals } from "./useQuestionReads";
import { isUnconfirmed } from "./answers";
import { decisionProblem, isMerge, mergeAction, type OpenCard } from "./mergeDecision";
import { createDrafts, isAnswer, keyOf, questionKey, undoMs, type AnswerError, type CardList, type HeldAnswer, type QuestionAnswer, type QuestionRef, type QuestionState } from "./questionsContext";

function cardList({ open = [], merges = [], closed = [], pending = [], server_time }: QuestionList): CardList {
  return {
    closed, open: [...open, ...merges].sort(cardOrder),
    pending: pending.map(item => ({ ...item, until: server_time ? deadline(item.action, server_time) : undefined })),
  };
}

type HeldMerge = HeldAnswer & { question: MergeQuestion };
const signatureOf = (question: OpenCard, { choice, text }: QuestionAnswer) =>
  JSON.stringify(isMerge(question) && choice ? [choice, text, question.merge.sha] : [choice, text]);

function without<Value>(entries: ReadonlyMap<string, Value>, key: string) {
  const rest = new Map(entries);
  return rest.delete(key) ? rest : entries;
}

export function useQuestionList(sessions: readonly Session[], workspace?: QuestionSignals): QuestionState {
  const [list, setList] = useState<CardList>();
  const [failed, setFailed] = useState(false);
  const [missed, setMissed] = useState<OpenCard[]>([]);
  const [drafts] = useState(createDrafts);
  const [merge, setHeld] = useState<HeldMerge>();
  const [sent, setSent] = useState<ReadonlySet<string>>(() => new Set());
  const [errors, setErrors] = useState<ReadonlyMap<string, AnswerError>>(() => new Map());
  // The held answer, for the timer and the page events: they come between renders.
  const holding = useRef<HeldMerge & { timer: number }>(undefined);
  // The open questions of the last list, and those whose answer is on its way:
  // a question that leaves them with an unsent answer was missed.
  const watched = useRef(new Map<string, OpenCard>());
  const sending = useRef(new Set<string>());
  // The key of the last request for each question. Repeating the same answer
  // repeats the key: an unconfirmed answer is never sent twice.
  const attempts = useRef(new Map<string, { signature: string; key: string }>());
  const release = useCallback(() => {
    const answer = holding.current;
    window.clearTimeout(answer?.timer);
    holding.current = undefined;
    setHeld(undefined);
    return answer;
  }, []);

  const settle = useCallback((next: CardList) => {
    const open = new Map([...next.open, ...next.pending].map(question => [keyOf(question), question]));
    const lost: OpenCard[] = [];
    for (const [key, question] of watched.current) {
      if (open.has(key)) continue;
      if (sending.current.has(key)) {
        open.set(key, question);
        continue;
      }
      // There is nothing left to answer, so nothing is sent and nothing can be undone.
      if (holding.current && keyOf(holding.current.question) === key) release();
      const draft = drafts.get(key);
      if (!isAnswer(draft)) continue;
      // Most likely its unconfirmed decision was carried out. If not, the merge
      // request comes back and finds its text.
      if (isMerge(question) && attempts.current.has(key)) continue;
      // Once the question is closed, the same answer from any device settles this draft.
      const closed = next.closed.find(other => keyOf(other) === key);
      if (closed?.state === "answered" && (closed.choice ?? 0) === draft.choice && (closed.answer ?? "") === draft.text.trim()) {
        drafts.clear(key);
        setErrors(previous => without(previous, key));
      } else lost.push(question);
    }
    // A merge request comes back with its new commit. What was typed stays in
    // its field, and the new commit waits for its own decision.
    for (const [key, question] of open) {
      if (!isMerge(question) || watched.current.has(key)) continue;
      setErrors(previous => without(previous, key));
      const { text } = drafts.get(key);
      if (text) drafts.set(key, { choice: 0, text });
      else drafts.clear(key);
    }
    watched.current = open;
    setMissed(previous => {
      const still = previous.filter(question => !open.has(keyOf(question)));
      return lost.length || still.length !== previous.length ? [...still, ...lost] : previous;
    });
  }, [drafts, release]);

  const { reload, invalidate } = useQuestionReads(sessions, workspace, receive, () => setFailed(true));
  const answers = useQuestionAnswers(list, setList, drafts, setErrors, invalidate, reload);

  function receive(response: QuestionList) {
    const next = cardList(response);
    answers.reconcile(next);
    settle(next);
    setList(next);
    setFailed(false);
  }

  const send = useCallback(async (question: MergeQuestion, value: QuestionAnswer) => {
    const id = keyOf(question);
    const signature = signatureOf(question, value);
    let attempt = attempts.current.get(id);
    if (attempt?.signature !== signature) {
      attempt = { signature, key: newIdentity() };
      attempts.current.set(id, attempt);
    }
    sending.current.add(id);
    setSent(previous => new Set(previous).add(id));
    try {
      await api.decideMergeRequest(question.conversation_id, question.number,
        { action: mergeAction(value.choice), sha: question.merge.sha, text: value.text }, attempt.key);
      invalidate();
      attempts.current.delete(id);
      drafts.clear(id);
      // The card must not come back while the next list is on its way.
      setList(previous => previous && { ...previous, open: previous.open.filter(other => keyOf(other) !== id) });
    } catch (reason) {
      const unconfirmed = isUnconfirmed(reason);
      // Nothing was done, so the next decision is a new one.
      if (!unconfirmed) attempts.current.delete(id);
      setErrors(previous => new Map(previous).set(id, { message: decisionProblem(reason), unconfirmed }));
    } finally {
      sending.current.delete(id);
      setSent(previous => {
        const rest = new Set(previous);
        rest.delete(id);
        return rest;
      });
      reload();
    }
  }, [drafts, invalidate, reload]);

  const flush = useCallback(() => {
    const answer = release();
    if (answer) void send(answer.question, answer.answer);
  }, [release, send]);

  const answer = useCallback((question: OpenCard, value: QuestionAnswer) => {
    flush();
    const id = keyOf(question);
    const trimmed = { choice: value.choice, text: value.text.trim() };
    drafts.set(id, value);
    setErrors(previous => without(previous, id));
    if (!isMerge(question)) {
      void answers.send(question, trimmed);
      return;
    }
    const next = { question, answer: trimmed, until: performance.now() + undoMs };
    // This answer may have arrived already, so there is nothing to take back:
    // sending it again only finds that out.
    if (attempts.current.get(id)?.signature === signatureOf(question, next.answer)) {
      void send(question, next.answer);
      return;
    }
    holding.current = { ...next, timer: window.setTimeout(flush, undoMs) };
    setHeld(next);
  }, [answers.send, drafts, flush, send]);

  const undo = useCallback(() => {
    const answer = release();
    if (!answer) return answers.held && answers.undo(answers.held);
    const id = keyOf(answer.question);
    drafts.set(id, { choice: 0, text: drafts.get(id).text });
    return answer.question;
  }, [answers.held, answers.undo, drafts, release]);

  // A hidden page may never run again. pagehide covers a browser that closes
  // the page without hiding it first.
  useEffect(() => {
    const onVisibility = () => { if (document.visibilityState === "hidden") flush(); };
    document.addEventListener("visibilitychange", onVisibility);
    window.addEventListener("pagehide", flush);
    return () => {
      document.removeEventListener("visibilitychange", onVisibility);
      window.removeEventListener("pagehide", flush);
      flush();
    };
  }, [flush]);

  const dismiss = useCallback((question: QuestionRef) => {
    const id = questionKey(question);
    drafts.clear(id);
    setMissed(previous => previous.filter(other => keyOf(other) !== id));
  }, [drafts]);

  const away = useMemo(() => {
    const keys = new Set(sent);
    if (merge) keys.add(keyOf(merge.question));
    for (const item of answers.local) keys.add(keyOf(item.question));
    for (const item of list?.pending ?? []) keys.add(keyOf(item));
    return keys;
  }, [merge, sent, list, answers.local]);
  const available = sessions.some(session => session.asks_questions && session.status !== "deleted")
    || Boolean(list?.open.length || list?.pending.length) || missed.length > 0;
  const held = merge ?? answers.held;
  const more = merge ? answers.count : Math.max(0, answers.count - 1);
  const undoProblem = answers.undoProblem;
  return useMemo(() => {
    const pending = list?.pending.map(item => ({
      ...item, local: answers.local.some(entry => keyOf(entry.question) === keyOf(item)),
    }));
    return { list: list && pending ? { ...list, pending } : list, available, failed, missed, dismiss,
      reload, answer, held: held && { ...held, more }, undo, undoProblem, away, errors, drafts };
  }, [list, answers.local, available, failed, missed, dismiss, reload, answer, held, more, undo, undoProblem, away, errors, drafts]);
}
