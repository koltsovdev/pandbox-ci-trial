import { MantineProvider } from "@mantine/core";
import { act, render, screen, within } from "@testing-library/react";
import { useMemo, useState } from "react";
import { vi } from "vitest";
import { api, APIError, type Question, type QuestionList, type Session } from "../../api";
import type { AnswerVoice } from "./AnswerField";
import { QuestionsPage } from "./QuestionsPage";
import { QuestionsContext, type QuestionState } from "./questionsContext";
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
export const later: Question = { ...limit, number: 19, question: "Rename the export?", blocks_task: false };

export const session = { id: "s1", asks_questions: true, display_identity: { name: "umbriel" } } as unknown as Session;
export const listOf = (open: Question[], closed: Question[] = []): QuestionList => ({ open, closed });
export const refusal = (status: number, code: string) =>
  new APIError({ status, code, message: code, body: {}, retryAfterMs: 0 } as ConstructorParameters<typeof APIError>[0]);

export const wait = (milliseconds = 0) => act(async () => { await vi.advanceTimersByTimeAsync(milliseconds); });

/** The page inside the app: the answers live above it and outlive it. */
export function renderQuestions({ open = [limit, drafts, later], closed = [] as Question[], voice, wanted }: {
  open?: Question[]; closed?: Question[]; voice?: AnswerVoice; wanted?: number;
} = {}) {
  vi.useFakeTimers({ now: new Date("2026-12-25T10:04:00Z") });
  vi.stubGlobal("matchMedia", () => ({ matches: false, addEventListener: vi.fn(), removeEventListener: vi.fn() }));
  const questions = vi.spyOn(api, "questions").mockResolvedValue(listOf(open, closed));
  const answer = vi.spyOn(api, "answerQuestion").mockResolvedValue({ message: { id: "m", state: "accepted" } });
  const onOpen = vi.fn();
  const app = {} as { state: QuestionState; showSessions: (sessions: Session[]) => void; showPage: (shown: boolean) => void };
  function App() {
    const [sessions, showSessions] = useState([session]);
    const [shown, showPage] = useState(true);
    const state = useQuestionList(sessions);
    Object.assign(app, { state, showSessions, showPage });
    const value = useMemo(() => ({ ...state, show: () => {} }), [state]);
    return <QuestionsContext.Provider value={value}>
      {shown ? <QuestionsPage sessions={sessions} wanted={wanted} voice={voice} onOpen={onOpen} /> : <p>Chat</p>}
    </QuestionsContext.Provider>;
  }
  const view = render(<MantineProvider env="test"><App /></MantineProvider>);
  return {
    view, questions, answer, onOpen, app,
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
