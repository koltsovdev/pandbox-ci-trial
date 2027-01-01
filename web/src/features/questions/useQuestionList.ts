import { useCallback, useMemo, useRef, useState } from "react";
import type { QuestionList, Session } from "../../api";
import { offersBranch, useBranchBoxes } from "./branchBox";
import { cardOrder, deadline, useQuestionAnswers } from "./useQuestionAnswers";
import { useQuestionReads, type QuestionSignals } from "./useQuestionReads";
import { actionAnswer, isMerge, mergeAndDeleteChoice, mergeChoice, type OpenCard } from "./mergeDecision";
import { createDrafts, isAnswer, keyOf, matchesAnswer, questionKey, type AnswerError, type CardList, type QuestionAnswer, type QuestionRef, type QuestionState } from "./questionsContext";

function cardList({ open = [], merges = [], closed = [], pending = [], server_time, answer_max_chars }: QuestionList): CardList {
  return {
    answerMaxChars: answer_max_chars, closed, open: [...open, ...merges].sort(cardOrder),
    pending: pending.map(item => ({ ...item, until: server_time ? deadline(item.action, server_time) : undefined })),
  };
}

function without<Value>(entries: ReadonlyMap<string, Value>, key: string) {
  const rest = new Map(entries);
  return rest.delete(key) ? rest : entries;
}

/** An agent can ask, or something it asked still needs the user. `without`: a sandbox that is being deleted. */
export function questionsAvailable(sessions: readonly Session[], { list, missed }: Pick<QuestionState, "list" | "missed">, without?: string) {
  return sessions.some(session => session.id !== without && session.asks_questions && session.status !== "deleted")
    || [...list?.open ?? [], ...list?.pending ?? [], ...missed].some(question => question.session_id !== without);
}

export function useQuestionList(sessions: readonly Session[], workspace?: QuestionSignals): QuestionState {
  const [list, setList] = useState<CardList>();
  const [failed, setFailed] = useState(false);
  const [missed, setMissed] = useState<OpenCard[]>([]);
  const [drafts] = useState(createDrafts);
  const [errors, setErrors] = useState<ReadonlyMap<string, AnswerError>>(() => new Map());
  const watched = useRef(new Map<string, OpenCard>());
  const { reload, invalidate } = useQuestionReads(sessions, workspace, receive, () => setFailed(true));
  const answers = useQuestionAnswers(list, setList, drafts, setErrors, invalidate, reload);
  // Only what the list does not know yet. A decision whose reply was lost may still be carried out.
  const decisions = useMemo(() => [
    ...(list?.open ?? []).flatMap(question => {
      const answer = errors.get(keyOf(question))?.check?.answer;
      return answer ? [{ question, answer }] : [];
    }), ...answers.local.filter(entry => !entry.listed)], [list, errors, answers.local]);
  const { deletesBranch, turnBranch, keepBoxes } = useBranchBoxes(decisions);

  function settle(next: CardList) {
    const open = new Map([...next.open, ...next.pending].map(question => [keyOf(question), question]));
    const lost: OpenCard[] = [];
    for (const [key, question] of watched.current) {
      if (open.has(key)) continue;
      const draft = drafts.get(key);
      if (!isAnswer(draft)) continue;
      const closed = next.closed.find(other => keyOf(other) === key);
      // Successful decisions leave the watch list. A failed one can instead
      // appear in Closed with the original comment and its outcome.
      if (isMerge(question)) {
        const action = closed?.last_action;
        const submitted = answers.submitted(key);
        const decision = action?.kind === "merge_decision" ? actionAnswer(action) : submitted.answer;
        if (matchesAnswer(draft, decision)) {
          // Disappearance alone cannot confirm a POST whose reply was lost.
          if (closed ? action?.state === "executed" : submitted.acknowledged) {
            drafts.clear(key);
            setErrors(previous => without(previous, key));
          }
          continue;
        }
      }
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
    keepBoxes(open);
    setMissed(previous => {
      const still = previous.filter(question => !open.has(keyOf(question)));
      return lost.length || still.length !== previous.length ? [...still, ...lost] : previous;
    });
  }

  function receive(response: QuestionList) {
    const next = cardList(response);
    settle(next);
    answers.reconcile(next);
    setList(next);
    setFailed(false);
  }

  const answer = useCallback((question: OpenCard, value: QuestionAnswer) => {
    const id = keyOf(question);
    drafts.set(id, value);
    // Undo and a refusal bring the card back as it was sent.
    if (isMerge(question) && offersBranch(question) && (value.choice === mergeChoice || value.choice === mergeAndDeleteChoice))
      turnBranch(question, value.choice === mergeAndDeleteChoice);
    setErrors(previous => without(previous, id));
    void answers.send(question, { choice: value.choice, text: value.text.trim() });
  }, [answers.send, drafts, turnBranch]);

  const undo = useCallback(() => answers.held && answers.undo(answers.held), [answers.held, answers.undo]);

  const dismiss = useCallback((question: QuestionRef) => {
    const id = questionKey(question);
    drafts.clear(id);
    setMissed(previous => previous.filter(other => keyOf(other) !== id));
  }, [drafts]);

  const away = useMemo(() => {
    const keys = new Set<string>();
    for (const item of answers.local) keys.add(keyOf(item.question));
    for (const item of list?.pending ?? []) keys.add(keyOf(item));
    return keys;
  }, [list, answers.local]);
  const available = questionsAvailable(sessions, { list, missed });
  const { held, waiting, undoProblem, lateUndoKey } = answers;
  const more = Math.max(0, answers.count - 1);
  return useMemo(() => {
    const pending = list?.pending.map(item => ({
      ...item, local: answers.local.some(entry => keyOf(entry.question) === keyOf(item)),
    }));
    return { list: list && pending ? { ...list, pending } : list, available, failed, missed, dismiss,
      reload, answer, waiting, held: held && { ...held, more }, undo, undoProblem, lateUndoKey, away, errors, drafts, deletesBranch, turnBranch };
  }, [list, answers.local, available, failed, missed, dismiss, reload, answer, waiting, held, more, undo, undoProblem, lateUndoKey, away, errors, drafts, deletesBranch, turnBranch]);
}
