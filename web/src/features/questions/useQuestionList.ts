import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { api, APIError, type Question, type QuestionList, type Session } from "../../api";
import { newIdentity } from "../../identity";
import { isAuthInterruption } from "../auth/authOutcome";
import { useProtectedRead } from "../auth/useProtectedRead";
import { answerProblem } from "./answers";
import { createDrafts, isAnswer, keyOf, questionKey, undoMs, type HeldAnswer, type QuestionAnswer, type QuestionRef, type QuestionState } from "./questionsContext";

const none: QuestionList = { open: [], closed: [] };

const signatureOf = ({ choice, text }: QuestionAnswer) => JSON.stringify([choice, text]);

function without<Value>(entries: ReadonlyMap<string, Value>, key: string) {
  const rest = new Map(entries);
  return rest.delete(key) ? rest : entries;
}

// The workspace stream names the open questions of each sandbox, so a change
// of this text is a change of the list.
function openQuestions(sessions: readonly Session[]) {
  return sessions.flatMap(session => session.open_questions?.length ? [`${session.id}:${session.open_questions.join()}`] : []).sort().join("|");
}

export function useQuestionList(sessions: readonly Session[]): QuestionState {
  const [list, setList] = useState<QuestionList>();
  const [failed, setFailed] = useState(false);
  const [missed, setMissed] = useState<Question[]>([]);
  const [request, setRequest] = useState(0);
  const [drafts] = useState(createDrafts);
  const [held, setHeld] = useState<HeldAnswer>();
  const [sent, setSent] = useState<ReadonlySet<string>>(() => new Set());
  const [errors, setErrors] = useState<ReadonlyMap<string, string>>(() => new Map());
  // The held answer, for the timer and the page events: they come between renders.
  const holding = useRef<HeldAnswer & { timer: number }>(undefined);
  // The open questions of the last list, and those whose answer is on its way:
  // a question that leaves them with an unsent answer was missed.
  const watched = useRef(new Map<string, Question>());
  const sending = useRef(new Set<string>());
  // The key of the last request for each question. Repeating the same answer
  // repeats the key: an unconfirmed answer is never sent twice.
  const attempts = useRef(new Map<string, { signature: string; key: string }>());
  const changes = useMemo(() => openQuestions(sessions), [sessions]);
  const reload = useCallback(() => setRequest(value => value + 1), []);
  const release = useCallback(() => {
    const answer = holding.current;
    window.clearTimeout(answer?.timer);
    holding.current = undefined;
    setHeld(undefined);
    return answer;
  }, []);

  const settle = useCallback((next: QuestionList) => {
    const open = new Map(next.open.map(question => [keyOf(question), question]));
    const lost: Question[] = [];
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
      const closed = next.closed.find(other => keyOf(other) === key);
      // An unconfirmed answer that did arrive is not a missed one.
      if (closed?.state === "answered" && (closed.choice ?? 0) === draft.choice && (closed.answer ?? "") === draft.text.trim()) drafts.clear(key);
      else lost.push(question);
    }
    watched.current = open;
    if (lost.length) setMissed(previous => [...previous, ...lost]);
  }, [drafts, release]);

  useProtectedRead(() => {
    const read = new AbortController();
    api.questions(read.signal).then(answer => {
      if (read.signal.aborted) return;
      const next = { ...none, ...answer };
      settle(next);
      setList(next);
      setFailed(false);
    }).catch(reason => {
      if (read.signal.aborted || isAuthInterruption(reason)) return;
      if (reason instanceof APIError && reason.status === 404) setList(none);
      else setFailed(true);
    });
    return () => read.abort();
  }, [changes, request, settle]);

  useEffect(() => {
    window.addEventListener("focus", reload);
    return () => window.removeEventListener("focus", reload);
  }, [reload]);

  const send = useCallback(async (question: Question, value: QuestionAnswer) => {
    const id = keyOf(question);
    const signature = signatureOf(value);
    let attempt = attempts.current.get(id);
    if (attempt?.signature !== signature) {
      attempt = { signature, key: newIdentity() };
      attempts.current.set(id, attempt);
    }
    sending.current.add(id);
    setSent(previous => new Set(previous).add(id));
    try {
      await api.answerQuestion(question.conversation_id, question.number, value, attempt.key);
      attempts.current.delete(id);
      drafts.clear(id);
      // The card must not come back while the next list is on its way.
      setList(previous => previous && { ...previous, open: previous.open.filter(other => keyOf(other) !== id) });
    } catch (reason) {
      setErrors(previous => new Map(previous).set(id, answerProblem(reason)));
    } finally {
      sending.current.delete(id);
      setSent(previous => {
        const rest = new Set(previous);
        rest.delete(id);
        return rest;
      });
      reload();
    }
  }, [drafts, reload]);

  const flush = useCallback(() => {
    const answer = release();
    if (answer) void send(answer.question, answer.answer);
  }, [release, send]);

  const answer = useCallback((question: Question, value: QuestionAnswer) => {
    flush();
    const id = keyOf(question);
    const next = { question, answer: { choice: value.choice, text: value.text.trim() }, at: Date.now() };
    drafts.set(id, value);
    setErrors(previous => without(previous, id));
    // This answer may have arrived already, so there is nothing to take back:
    // sending it again only finds that out.
    if (attempts.current.get(id)?.signature === signatureOf(next.answer)) {
      void send(question, next.answer);
      return;
    }
    holding.current = { ...next, timer: window.setTimeout(flush, undoMs) };
    setHeld(next);
  }, [drafts, flush, send]);

  const undo = useCallback(() => {
    const answer = release();
    if (!answer) return;
    const id = keyOf(answer.question);
    drafts.set(id, { choice: 0, text: drafts.get(id).text });
    return answer.question;
  }, [drafts, release]);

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

  const away = useMemo(() => held ? new Set(sent).add(keyOf(held.question)) : sent, [held, sent]);
  const available = sessions.some(session => session.asks_questions && session.status !== "deleted") || Boolean(list?.open.length) || missed.length > 0;
  return useMemo(() => ({ list, available, failed, missed, dismiss, reload, answer, held, undo, away, errors, drafts }),
    [list, available, failed, missed, dismiss, reload, answer, held, undo, away, errors, drafts]);
}
