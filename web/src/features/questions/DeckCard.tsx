import { useRef, type RefObject } from "react";
import type { ClosedQuestion, Question, QuestionAction } from "../../api";
import { Button } from "../../ui/Button";
import { Markdown } from "../../ui/Markdown";
import { effort, isYesNo, no, optionName, yes } from "./answers";
import { AnswerField, type AnswerVoice } from "./AnswerField";
import { useCardWidth, useCut } from "./cardFit";
import { CardFrame, isFront, type CardPosition } from "./CardFrame";
import { QuestionGallery } from "./QuestionGallery";
import { chosenOption, QuestionOutcome, UnsentAnswer } from "./QuestionOutcome";
import { questionRef, useDraft } from "./questionsContext";
import { SelectableButton } from "./SelectableButton";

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
          <SelectableButton className="deck-option" data-answer={yesNo ? choice === yes ? "yes" : "no" : undefined}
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
          </SelectableButton>
        </li>;
      })}
    </ol>
  </section>;
}

/** What the deck gives each of its cards. */
export type DeckCardProps = {
  position: CardPosition;
  /** Set when the card left the list before the user's answer was sent. */
  missed?: boolean;
  pending?: QuestionAction;
  /** The width the deck gives the card, one of those it chose with `onWidth`. */
  width?: string;
  room: number;
  onWidth: (width: string) => void;
  body: RefObject<HTMLDivElement | null>;
  onUnfold: (unfolded: boolean) => void;
  disabled: boolean;
  error?: string;
  voice?: AnswerVoice;
  onChoose: (choice: number) => void;
  onSend: (text: string) => void;
  onRetry?: () => void;
};

/** What went wrong with the answer the card still keeps. */
export function CardError({ answered, error, disabled, onRetry }: { answered?: string; error: string; disabled: boolean; onRetry?: () => void }) {
  return <div className="deck-error" role="alert">
    <p>{answered && <strong dir="auto">{answered}. </strong>}{error}</p>
    {onRetry && <Button appearance="compact" disabled={disabled || !answered} onClick={onRetry}>Try again</Button>}
  </div>;
}

export function DeckCard({ question, outcome, position, missed, pending, width, room, onWidth, body, onUnfold, disabled, error, voice, onChoose, onSend, onRetry }: DeckCardProps & {
  question: Question; outcome?: ClosedQuestion;
}) {
  const { unfolded } = position;
  const [draft] = useDraft(questionRef(question));
  const card = useRef<HTMLElement>(null);
  const cut = useCut(card, body, unfolded);
  const illustrated = !missed && Boolean(question.images?.length);
  useCardWidth(card, body, { width, wide: illustrated || Boolean(question.details) && !missed, unfolded, content: error, room, onChoose: onWidth });
  const yesNo = isYesNo(question);
  const recommended = question.options[question.recommended - 1];
  const foldable = cut || Boolean(question.details);
  const answered = draft.choice > 0 ? optionName(question.options[draft.choice - 1]?.label ?? "") : draft.text.trim();
  const options = <Options question={question} disabled={disabled} onChoose={onChoose} />;
  const content = <>
    <div className="deck-body" ref={body} tabIndex={0}>
      <h2 dir="auto">{question.question}</h2>
      {illustrated && isFront(position) && <QuestionGallery question={question} />}
      {missed ? <>
        {outcome && <QuestionOutcome outcome={outcome} />}
        <UnsentAnswer target={questionRef(question)} name={choice => chosenOption(question.options, choice)} />
      </> : <>
        {error && <CardError answered={answered} error={error} disabled={disabled} onRetry={onRetry} />}
        <div className="deck-why">
          <section><h3>Context</h3><p className="deck-clip" dir="auto">{question.context}</p></section>
          <section><h3>Problem</h3><p className="deck-clip" dir="auto">{question.problem}</p></section>
        </div>
        {unfolded && question.details && <div className="deck-details"><Markdown text={question.details} copyCode /></div>}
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
  </>;
  return <CardFrame card={card} shown={question} position={position} many={question.options.length > 3} tone={question.blocks_task ? "warning" : undefined}
    mark={missed ? "Closed before your answer" : question.blocks_task ? "Blocks the task" : "Can wait"}
    over={yesNo && !missed && <>
      <span className="deck-stamp" data-answer="yes" aria-hidden="true">YES</span>
      <span className="deck-stamp" data-answer="no" aria-hidden="true">NO</span>
    </>}>
    {illustrated ? <div className="deck-illustrated">{content}</div> : content}
    {!missed && <AnswerField question={question} label="Your own answer" pending={Boolean(pending)} active={isFront(position)} voice={voice} onSend={onSend} />}
  </CardFrame>;
}

/** The option a key or a swipe to the side stands for on a yes/no card. */
export const swipedChoice = (side: -1 | 1) => side > 0 ? yes : no;
