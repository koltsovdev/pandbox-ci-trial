import { useEffect, useLayoutEffect, useRef, useState } from "react";
import type { ClosedQuestion as Closed, Session } from "../../api";
import { Button } from "../../ui/Button";
import type { AnswerVoice } from "./AnswerField";
import type { DeletionOutcome } from "./DeckNotice";
import { QuestionDeck } from "./QuestionDeck";
import { QuestionGallery } from "./QuestionGallery";
import { QuestionOutcome } from "./QuestionOutcome";
import { Age, Badge } from "./QuestionPlace";
import { keyOf, useQuestions } from "./questionsContext";
import "./questions.css";

const settlePollMs = 5000;
const ageTickMs = 30_000;

const undelivered: Record<string, string> = {
  accepted: "The agent has not read this answer yet.",
  sending: "The agent has not read this answer yet.",
  failed: "This answer did not reach the agent.",
  canceled: "This answer was canceled before the agent read it.",
  unknown: "Pandbox could not confirm that the agent read this answer.",
};

function ClosedQuestion({ question, now, session, sessionsReady, onOpen, target }: {
  target: boolean;
  question: Closed; now: number; session?: Session; sessionsReady: boolean; onOpen: (session: Session) => void;
}) {
  const card = useRef<HTMLElement>(null);
  useLayoutEffect(() => {
    if (!target) return;
    card.current?.focus({ preventScroll: true });
    card.current?.scrollIntoView?.({ block: "nearest" });
  }, [target]);
  const state = question.message_state ?? "";
  const problem = undelivered[state];
  const deleted = session ? session.status === "deleted" : sessionsReady;
  return <article ref={card} tabIndex={target ? -1 : undefined} className="question-card" aria-label={question.question}>
    <div className="question-card-header">
      <Badge question={question} />
      <span className="question-place">{question.repository}</span>
      <Age since={question.closed_at ?? question.asked_at} now={now} />
    </div>
    <h2 dir="auto">{question.question}</h2>
    {Boolean(question.images?.length) && (deleted
      ? <span className="question-note">Image unavailable</span>
      : <QuestionGallery question={question} answered />)}
    <QuestionOutcome outcome={question} />
    {problem && <p className="question-note" data-tone={state === "accepted" || state === "sending" ? undefined : "danger"}>
      {problem} {session && <Button variant="link" className="question-link" onClick={() => onOpen(session)}>Open chat</Button>}
    </p>}
  </article>;
}

export function QuestionsPage({ sessions, sessionsReady = true, wanted, voice, deletion, onOpen }: {
  sessions: readonly Session[]; onOpen: (session: Session) => void; voice?: AnswerVoice;
  /** False until all sandboxes are known. */
  sessionsReady?: boolean;
  /** The number to open in the deck or in Answered. */
  wanted?: number;
  deletion?: DeletionOutcome;
}) {
  const { list, available, failed, reload } = useQuestions();
  const [view, setView] = useState<"open" | "answered" | "target">();
  if (!view && list) {
    const matches = (card: { number: number }) => card.number === wanted;
    setView(wanted && !list.open.some(matches) && list.closed.some(matches) ? "target" : "open");
  }
  const [now, setNow] = useState(Date.now);
  useEffect(() => {
    const timer = window.setInterval(() => setNow(Date.now()), ageTickMs);
    return () => window.clearInterval(timer);
  }, []);
  const closed = list?.closed ?? [];
  const settling = view !== "open" && closed.some(question => question.message_state === "accepted" || question.message_state === "sending");
  useEffect(() => {
    if (!settling) return;
    const timer = window.setTimeout(reload, settlePollMs);
    return () => window.clearTimeout(timer);
  }, [settling, reload, list]);

  const failure = failed && <p className="question-note" data-tone="danger" role="alert">
    Questions could not be loaded. <Button variant="link" className="question-link" onClick={reload}>Retry</Button>
  </p>;
  if (list && available && view === "open") return <div className="questions-page" data-deck>
    {failure}
    <QuestionDeck sessions={sessions} wanted={wanted} now={now} voice={voice} deletion={deletion} onOpen={onOpen} onAnswered={() => setView("answered")} />
  </div>;
  return <div className="questions-page">
    <header className="questions-header">
      <h1>{available && view && view !== "open" ? "Answered" : "Questions"}</h1>
      {list && available && <Button variant="link" className="question-link" onClick={() => setView("open")}>Open questions</Button>}
    </header>
    {failure}
    {!list || !available && !sessionsReady ? !failed && <p className="questions-empty" role="status">Loading questions…</p>
      : !available ? <p className="questions-empty">Turn on “Ask you questions” when you create a sandbox.</p>
      : closed.length ? <section className="questions-group" aria-label="Answered">
        {closed.map(question => <ClosedQuestion key={keyOf(question)} question={question} now={now} onOpen={onOpen}
          target={view === "target" && question.number === wanted}
          session={sessions.find(session => session.id === question.session_id)} sessionsReady={sessionsReady} />)}
      </section>
      : <p className="questions-empty">No answered questions yet.</p>}
  </div>;
}
