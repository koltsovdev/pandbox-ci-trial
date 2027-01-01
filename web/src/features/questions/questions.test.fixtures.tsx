import { MantineProvider } from "@mantine/core";
import { act, render, screen, within } from "@testing-library/react";
import { useMemo, useState } from "react";
import { vi } from "vitest";
import { api, APIError, type ClosedQuestion, type MergeQuestion, type PendingQuestion, type PipelineJob, type Question, type QuestionList, type Session } from "../../api";
import { isMerge, type OpenCard } from "./mergeDecision";
import type { AnswerVoice } from "./AnswerField";
import type { DeletionOutcome } from "./DeckNotice";
import { QuestionsPage } from "./QuestionsPage";
import { QuestionsContext, type QuestionState } from "./questionsContext";
import type { QuestionSignals } from "./useQuestionReads";
import { useQuestionList } from "./useQuestionList";

const asked = { state: "open", asked_at: "2026-12-25T10:00:00Z", conversation_id: "c1", session_id: "s1", repository: "atlas" };
export const limit: Question = {
  ...asked, number: 17, question: "What do clients see at the limit?", context: "The API has no limits.", problem: "Three answers fit.",
  options: [
    { label: "Refuse at once", pros: "Simple.", cons: "Clients break.", effort_hours: 6 },
    { label: "Slow down", pros: "Nothing breaks.", cons: "Hides the limit.", effort_hours: 2.5 },
    { label: "Leave it", pros: "No work.", cons: "One client can stop everyone.", effort_hours: 0 },
  ],
  recommended: 1, reason: "It explains itself.", blocks_task: true,
};
export const drafts: Question = {
  ...asked, number: 18, question: "Show drafts in the channel?", context: "Nine of twelve are drafts.", problem: "Ready ones get lost.",
  options: [
    { label: "yes", pros: "All work is visible.", cons: "A long list.", effort_hours: 0 },
    { label: "no", pros: "Only what can be merged.", cons: "Drafts are hidden.", effort_hours: 0 },
  ],
  recommended: 2, reason: "A draft appears once it is ready.", blocks_task: true,
};
const { state: _, ...place } = asked;
export const ready: MergeQuestion = {
  ...place, number: 20, question: "Retry a declined card once a day", blocks_task: true,
  sandbox: { name: "umbriel" } as MergeQuestion["sandbox"],
  merge: {
    iid: 12, url: "https://gitlab.example/mr/12", done: "A declined card is charged again.", checked: "Tests of the charges.", attention: "The letter goes out last.",
    source_branch: "feat/retry", target_branch: "main", sha: "head", files: 11, additions: 390, deletions: 42, can_decide: true,
    pipeline: { id: 324, url: "https://gitlab.example/p/324", status: "success", seconds: 1560, finished_at: "2026-12-25T10:00:00Z", optional_failed: 1 },
  },
};
export const jobOf = (job: Partial<PipelineJob>): PipelineJob =>
  ({ name: "unit", stage: "test", status: "success", url: "https://gitlab.example/jobs/1", optional: false, seconds: 374, runs: 1, ...job });
export const later: Question = { ...limit, number: 19, question: "Rename the export?", blocks_task: false };

/** A closed question as V1 serves it: without its form. */
export const closedOf = ({ context: _context, problem: _problem, options: _options, recommended: _recommended, reason: _reason, details: _details, ...rest }: Question,
  outcome: Pick<ClosedQuestion, "state"> & Partial<ClosedQuestion>): ClosedQuestion => ({ ...rest, closed_at: "2026-12-25T10:03:00Z", ...outcome });

export const session = { id: "s1", display_title: "API limits", asks_questions: true, display_identity: { name: "umbriel" } } as unknown as Session;
// Use a different clock from the browser.
export const serverTime = "2026-12-25T11:00:00.000Z";
export function pendingOf(question: Question, actionID = "other"): PendingQuestion {
  return { ...question, action: {
    action_id: actionID, kind: "answer", state: "pending", can_undo: true,
    undo_until: "2026-12-25T11:00:05.000Z", conversation_id: question.conversation_id, number: question.number,
  } };
}
export function pendingMerge(state: "pending" | "executing" | "checking" = "pending"): PendingQuestion {
  return { ...ready, action: {
    ...pendingOf(limit, "decision").action, kind: "merge_decision", number: ready.number, action: "merge",
    sha: ready.merge.sha, target_branch: ready.merge.target_branch, state, can_undo: state === "pending",
  } };
}
export const listOf = (open: OpenCard[], closed: ClosedQuestion[] = []): QuestionList =>
  ({ pending: [], server_time: serverTime, open: open.filter((card): card is Question => !isMerge(card)), merges: open.filter(isMerge), closed });
export const refusal = (status: number, code: string, message = code) =>
  new APIError({ status, code, message, body: {}, retryAfterMs: 0 } as ConstructorParameters<typeof APIError>[0]);

export const wait = (milliseconds = 0) => act(async () => { await vi.advanceTimersByTimeAsync(milliseconds); });

/** The page inside the app: the answers live above it and outlive it. */
export function renderQuestions({ open = [limit, drafts, later] as OpenCard[], closed = [] as ClosedQuestion[], pending = [], voice, wanted, reducedMotion = false, phone = false }: {
  open?: OpenCard[]; closed?: ClosedQuestion[]; pending?: PendingQuestion[]; voice?: AnswerVoice; wanted?: number; reducedMotion?: boolean; phone?: boolean;
} = {}) {
  vi.useFakeTimers({ now: new Date("2026-12-25T10:04:00Z") });
  vi.stubGlobal("matchMedia", (query: string) => ({ matches: query.includes("reduced-motion") ? reducedMotion : phone && query.includes("max-width"), addEventListener: vi.fn(), removeEventListener: vi.fn() }));
  const questions = vi.spyOn(api, "questions").mockResolvedValue({ ...listOf(open, closed), pending });
  const answer = vi.spyOn(api, "answerQuestion").mockImplementation(async (conversation_id, number, value, key) => ({
    action: { ...pendingOf(limit, key).action, conversation_id, number, ...value }, server_time: serverTime,
  }));
  const undo = vi.spyOn(api, "undoQuestion").mockImplementation(async (conversation_id, number, key) => ({
    action: { kind: "answer", conversation_id, number, action_id: key, state: "cancelled", can_undo: false }, server_time: serverTime,
  }));
  const decide = vi.spyOn(api, "decideMergeRequest").mockImplementation(async (conversation_id, number, value, key) => ({
    action: { ...pendingMerge().action, conversation_id, number, action_id: key, ...value }, server_time: serverTime,
  }));
  const undoMerge = vi.spyOn(api, "undoMergeDecision").mockImplementation(async (conversation_id, number, key) => ({
    action: { kind: "merge_decision", conversation_id, number, action_id: key, state: "cancelled", can_undo: false }, server_time: serverTime,
  }));
  const pipeline = vi.spyOn(api, "mergeRequestPipeline").mockResolvedValue({ jobs: [], more: false });
  const onOpen = vi.fn();
  const app = {} as { state: QuestionState; signal: (value: QuestionSignals) => void; showSessions: (sessions: Session[]) => void; showPage: (shown: boolean) => void; showDeletion: (deletion?: DeletionOutcome) => void };
  function App() {
    const [sessions, showSessions] = useState([session]);
    const [shown, showPage] = useState(true);
    const [deletion, showDeletion] = useState<DeletionOutcome>();
    const [workspace, signal] = useState<QuestionSignals>();
    const state = useQuestionList(sessions, workspace);
    Object.assign(app, { state, signal, showSessions, showPage, showDeletion });
    const value = useMemo(() => ({ ...state, show: () => {} }), [state]);
    return <QuestionsContext.Provider value={value}>
      {shown ? <QuestionsPage sessions={sessions} wanted={wanted} voice={voice} deletion={deletion} onOpen={onOpen} /> : <p>Chat</p>}
    </QuestionsContext.Provider>;
  }
  const view = render(<MantineProvider env="test"><App /></MantineProvider>);
  return {
    view, questions, answer, undo, decide, undoMerge, pipeline, onOpen, app,
    ready: () => wait(),
    /** The list as V1 serves it from now on, read as after an event of the stream. */
    serve: async (next: QuestionList) => {
      questions.mockResolvedValue(next);
      act(() => app.state.reload());
      await wait();
    },
  };
}

/** The front card: the others are hidden from assistive technology. */
export const front = () => screen.getByRole("article");
export const card = () => within(front());
