import { useRef, type CSSProperties, type RefObject } from "react";
import type { Question } from "../../api";
import { Button } from "../../ui/Button";
import { Markdown } from "../../ui/Markdown";
import { effort, isYesNo, no, optionName, yes } from "./answers";
import { AnswerField, type AnswerVoice } from "./AnswerField";
import { useCardWidth, useCut } from "./cardFit";
import { QuestionOutcome, UnsentAnswer } from "./QuestionOutcome";
import { Age, Badge } from "./QuestionPlace";
import { questionRef, useDraft } from "./questionsContext";

function Options({ question, disabled, onChoose }: { question: Question; disabled: boolean; onChoose: (choice: number) => void }) {
  const yesNo = isYesNo(question);
  // Each answer stands at the side it is swiped to.
  const choices = yesNo ? [no, yes] : question.options.map((_, index) => index + 1);
  return <section className="deck-pick" data-sides={yesNo || undefined}>
    <h3>Options</h3>
    <ol className="deck-options">
      {choices.map(choice => {
        const option = question.options[choice - 1];
        const recommended = choice === question.recommended;
        return <li key={choice}>
          <button type="button" className="deck-option" data-answer={yesNo ? choice === yes ? "yes" : "no" : undefined}
            data-recommended={recommended || undefined} disabled={disabled} onClick={() => onChoose(choice)}>
            <span className="deck-option-name">
              {!yesNo && <span className="deck-option-number">{choice}</span>}
              {yesNo && choice === no && <span aria-hidden="true">←</span>}
              <strong dir="auto">{yesNo ? optionName(option.label) : option.label}</strong>
              {yesNo && choice === yes && <span aria-hidden="true">→</span>}
              {recommended && <span className="deck-recommended">Recommended</span>}
              <span className="deck-option-effort">{effort(option.effort_hours)}</span>
            </span>
            <span className="deck-option-point" data-kind="pro"><span role="img" aria-label="For:">+</span><span className="deck-clip" dir="auto">{option.pros}</span></span>
            <span className="deck-option-point" data-kind="con"><span role="img" aria-label="Against:">−</span><span className="deck-clip" dir="auto">{option.cons}</span></span>
          </button>
        </li>;
      })}
    </ol>
  </section>;
}

export type DeckCardProps = {
  question: Question;
  /** Set when the question closed elsewhere before the user's answer was sent. */
  missed?: boolean;
  outcome?: Question;
  /** 0 is the front card, 1 and 2 are the edges behind it, -1 has been passed. */
  place: number;
  leaving?: "left" | "right" | "up";
  /** The width the deck gives the card, one of those it chose with `onWidth`. */
  width?: string;
  room: number;
  onWidth: (width: string) => void;
  body: RefObject<HTMLDivElement | null>;
  now: number;
  unfolded: boolean;
  onUnfold: (unfolded: boolean) => void;
  disabled: boolean;
  error?: string;
  voice?: AnswerVoice;
  onChoose: (choice: number) => void;
  onSend: (text: string) => void;
  onRetry: () => void;
  onOpenChat?: () => void;
};

export function DeckCard({ question, missed, outcome, place, leaving, width, room, onWidth, body, now, unfolded, onUnfold, disabled, error, voice, onChoose, onSend, onRetry, onOpenChat }: DeckCardProps) {
  const front = place === 0 && !leaving;
  const [draft] = useDraft(questionRef(question));
  const card = useRef<HTMLElement>(null);
  const cut = useCut(card, body, unfolded);
  useCardWidth(card, body, { width, details: Boolean(question.details) && !missed, unfolded, error, room, onChoose: onWidth });
  const yesNo = isYesNo(question);
  const recommended = question.options[question.recommended - 1];
  const foldable = cut || Boolean(question.details);
  const answered = draft.choice > 0 ? optionName(question.options[draft.choice - 1]?.label ?? "") : draft.text.trim();
  const options = <Options question={question} disabled={disabled} onChoose={onChoose} />;
  const origin = <><Badge question={question} /><span className="deck-place">{question.repository}</span></>;
  return <article className="deck-card" ref={card} aria-label={question.question} data-place={place} data-leaving={leaving} data-unfolded={unfolded || undefined}
    data-many={question.options.length > 3 || undefined} data-front={front || undefined} inert={!front} aria-hidden={!front || undefined}
    style={{ "--deck-room": question.sandbox?.background } as CSSProperties}>
    {yesNo && !missed && <>
      <span className="deck-stamp" data-answer="yes" aria-hidden="true">YES</span>
      <span className="deck-stamp" data-answer="no" aria-hidden="true">NO</span>
    </>}
    <div className="deck-card-header">
      {onOpenChat ? <button type="button" className="deck-origin" title="Open chat" onClick={onOpenChat}>{origin}</button>
        : <span className="deck-origin">{origin}</span>}
      <Age since={question.asked_at} now={now} />
      <span className="deck-urgency" data-blocks={question.blocks_task || undefined}>
        {missed ? "Closed before your answer" : question.blocks_task ? "Blocks the task" : "Can wait"}
      </span>
    </div>
    <div className="deck-body" ref={body} tabIndex={0}>
      <h2 dir="auto">{question.question}</h2>
      {missed ? <>
        {outcome && <QuestionOutcome outcome={outcome} />}
        <UnsentAnswer target={questionRef(question)} options={question.options} />
      </> : <>
        {error && <div className="deck-error" role="alert">
          <p>{answered && <strong dir="auto">{answered}. </strong>}{error}</p>
          <Button appearance="compact" disabled={disabled || !answered} onClick={onRetry}>Try again</Button>
        </div>}
        <div className="deck-why">
          <section><h3>Context</h3><p className="deck-clip" dir="auto">{question.context}</p></section>
          <section><h3>Problem</h3><p className="deck-clip" dir="auto">{question.problem}</p></section>
        </div>
        {unfolded && question.details && <div className="deck-details"><Markdown text={question.details} /></div>}
        <div className="deck-advice">
          <section><h3>Recommendation</h3>
            <p className="deck-clip" dir="auto">
              {recommended && <strong>{optionName(recommended.label).replace(/[.!?…]*$/, ".")} </strong>}{question.reason}
            </p>
          </section>
          {foldable && <Button variant="secondary" className="deck-unfold" aria-expanded={unfolded} onClick={() => {
            if (unfolded && body.current) body.current.scrollTop = 0;
            onUnfold(!unfolded);
          }}>{unfolded ? "Collapse" : "Expand"}</Button>}
        </div>
        {!yesNo && options}
      </>}
    </div>
    {yesNo && !missed && options}
    {!missed && <AnswerField question={question} active={front} voice={voice} onSend={onSend} />}
  </article>;
}

/** The option a key or a swipe to the side stands for on a yes/no card. */
export const swipedChoice = (side: -1 | 1) => side > 0 ? yes : no;
