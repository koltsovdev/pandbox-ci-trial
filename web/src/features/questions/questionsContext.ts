import { createContext, useContext, useSyncExternalStore } from "react";
import type { ClosedQuestion, MergeQuestion, PendingQuestion } from "../../api";
import type { OpenCard } from "./mergeDecision";

export type QuestionRef = { conversation: string; number: number };
export type QuestionAnswer = { choice: number; text: string };
/** `unconfirmed`: the answer may have arrived. Otherwise it was refused. */
export type AnswerError = {
  message: string;
  unconfirmed: boolean;
  check?: { sha: string; target_branch: string; answer: QuestionAnswer; retry: () => void };
};
/** The action shown in the Undo bar. The countdown starts once the server supplies its deadline. */
export type HeldAnswer = { question: OpenCard; answer: QuestionAnswer; until?: number; undoing?: boolean; remote?: boolean; more?: number };

export const undoMs = 5000;
export const undoFailedMessage = "Couldn’t confirm Undo. Try again.";
export const questionKey = ({ conversation, number }: QuestionRef) => `${conversation}:${number}`;
export const questionRef = (question: Pick<OpenCard, "conversation_id" | "number">): QuestionRef => ({ conversation: question.conversation_id, number: question.number });
export const keyOf = (question: Pick<OpenCard, "conversation_id" | "number">) => questionKey(questionRef(question));

const noDraft: QuestionAnswer = { choice: 0, text: "" };
export const isAnswer = ({ choice, text }: QuestionAnswer) => choice > 0 || Boolean(text.trim());

export const matchesAnswer = (draft: QuestionAnswer, answer?: QuestionAnswer) =>
  draft.choice === answer?.choice && draft.text.trim() === answer.text;

/** The unsent answers, by question. They outlive the card that shows them:
 * a card that was left and a refused answer both keep what was chosen and typed. */
export function createDrafts() {
  const drafts = new Map<string, QuestionAnswer>();
  const revisions = new Map<string, number>();
  const listeners = new Set<() => void>();
  const changed = (key: string) => {
    revisions.set(key, (revisions.get(key) ?? 0) + 1);
    for (const listener of listeners) listener();
  };
  return {
    hasDraft: () => Array.from(drafts.values()).some(draft => draft.choice > 0 || draft.text.length > 0),
    get: (key: string) => drafts.get(key) ?? noDraft,
    set: (key: string, draft: QuestionAnswer) => { drafts.set(key, draft); changed(key); },
    clear: (key: string) => { if (drafts.delete(key)) changed(key); },
    /** Grows with every change of the draft. */
    revision: (key: string) => revisions.get(key) ?? 0,
    subscribe: (listener: () => void) => {
      listeners.add(listener);
      return () => { listeners.delete(listener); };
    },
  };
}

/** The cards of the page: `open` holds the questions and the merge requests in the order they are shown. */
export type PendingCard = PendingQuestion & { until?: number; local?: boolean };
export type CardList = { answerMaxChars?: number; open: OpenCard[]; closed: ClosedQuestion[]; pending: PendingCard[] };

export type WaitingDecision = {
  key: string; actionId: string; title: string; status: string;
  undoing?: boolean; undoFailed?: boolean; undo: () => Promise<OpenCard | undefined>;
};

export type QuestionState = {
  list?: CardList;
  /** An agent can ask, or something it asked still needs the user. */
  available: boolean;
  failed: boolean;
  /** Questions that closed elsewhere, and merge requests that changed, before
   * the user's answer to them was sent. */
  missed: OpenCard[];
  dismiss: (question: QuestionRef) => void;
  reload: () => void;
  /** Answers and decisions go to the server immediately. */
  answer: (question: OpenCard, answer: QuestionAnswer) => void;
  held?: HeldAnswer;
  /** These decisions can only be undone from their own rows. */
  waiting: readonly WaitingDecision[];
  undoProblem?: string;
  lateUndoKey?: string;
  /** Restore the card only after cancellation is confirmed. */
  undo: () => Promise<OpenCard | undefined> | undefined;
  /** The questions whose answer is held or on its way. */
  away: ReadonlySet<string>;
  /** What went wrong with the last answer to a question. */
  errors: ReadonlyMap<string, AnswerError>;
  drafts: ReturnType<typeof createDrafts>;
  /** Whether the box of a merge request is on when its card opens. */
  deletesBranch: (question: MergeQuestion) => boolean;
  turnBranch: (question: MergeQuestion, on: boolean) => void;
};
export type Questions = QuestionState & {
  /** Opens the card of an open question on the Questions page. */
  show: (number: number) => void;
};

export const QuestionsContext = createContext<Questions>({
  available: false, failed: false, missed: [], waiting: [], dismiss: () => {}, reload: () => {}, answer: () => {}, undo: () => undefined,
  away: new Set(), errors: new Map(), drafts: createDrafts(), show: () => {},
  deletesBranch: () => false, turnBranch: () => {},
});

export function useQuestions() {
  return useContext(QuestionsContext);
}

export function useDraft(question: QuestionRef) {
  const { drafts } = useQuestions();
  const key = questionKey(question);
  const draft = useSyncExternalStore(drafts.subscribe, () => drafts.get(key));
  return [draft, (value: QuestionAnswer) => drafts.set(key, value)] as const;
}
