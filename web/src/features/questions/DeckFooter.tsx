import { useState, type ReactNode } from "react";
import { VisuallyHidden } from "@mantine/core";
import { Button } from "../../ui/Button";
import { optionName } from "./answers";
import { decisionLabel, isMerge, mergeLabels } from "./mergeDecision";
import type { DeckItem } from "./QuestionDeck";
import { keyOf, undoFailedMessage, undoMs, useQuestions, type HeldAnswer, type QuestionState } from "./questionsContext";

function UndoBar({ held, onUndo }: { held: HeldAnswer; onUndo: () => void }) {
  const { question, answer, remote, more = 0 } = held;
  const label = isMerge(question) ? decisionLabel(question, answer) : answer.choice ? optionName(question.options[answer.choice - 1]?.label ?? "") : answer.text;
  // The page can open while an answer already waits.
  const [passed] = useState(() => held.until === undefined ? 0 : undoMs - (held.until - performance.now()));
  return <div className="deck-undo">
    <span className="deck-undo-text">{remote ? "On another device: " : !isMerge(question) && "Answer: "}<strong dir="auto">{label}</strong></span>
    {more > 0 && <span className="deck-undo-more">{more} more</span>}
    <Button disabled={held.undoing} onClick={onUndo} aria-keyshortcuts={remote ? undefined : "Escape"}>
      Undo{!remote && <kbd aria-hidden="true">Esc</kbd>}
    </Button>
    <span className="deck-undo-time" aria-hidden="true" style={{ animationDuration: `${undoMs}ms`, animationDelay: `${-passed}ms`, animationPlayState: held.until === undefined ? "paused" : "running" }} />
  </div>;
}

/** The host may have got a decision and refused it, so it was not just unsent. */
function unsentText({ question, missed }: DeckItem, unconfirmed = false) {
  const merge = isMerge(question);
  if (missed) return merge ? `A ${mergeLabels(question.merge.host).request.toLowerCase()} changed before your decision.` : "A question closed before your answer.";
  return `${merge ? "A decision" : "An answer"} ${unconfirmed ? "may not have been" : "was not"} ${merge ? "carried out" : "sent"}.`;
}

export function DeckFooter({ cards, currentKey, dictating, onUndo, onShow, children }: {
  cards: readonly DeckItem[]; currentKey?: string; dictating: boolean;
  onUndo: (cancel?: QuestionState["undo"]) => void; onShow: (key: string) => void; children: ReactNode;
}) {
  const { held, waiting, errors, undoProblem } = useQuestions();
  // What the user must know about another card: its answer is not accepted.
  const unsent = cards.find(item => item.key !== currentKey && (item.missed || errors.has(item.key)));
  return <div className="deck-bottom">
    <VisuallyHidden role="status">{held?.remote
      ? `${isMerge(held.question) ? "Decision made" : "Answered"} on another device. You can undo it for a few seconds.`
      : held ? `${isMerge(held.question) ? "Decision" : "Answer"} taken. You can undo it for a few seconds.` : ""}</VisuallyHidden>
    {held && <UndoBar key={`${keyOf(held.question)}:${held.until}`} held={held} onUndo={() => onUndo()} />}
    {waiting.length > 0 && <div className="deck-waiting-list">
      {waiting.map(({ title, status, actionId, undo, undoing, undoFailed }) =>
        <div className="deck-undo deck-waiting" key={actionId} role="group" aria-label={title}>
          <div className="deck-waiting-copy">
            <span>{status}</span>
            <strong className="deck-undo-text" dir="auto" title={title}>{title}</strong>
            {undoFailed && <span role="alert">{undoFailedMessage}</span>}
          </div>
          <Button appearance="compact" variant="secondary" disabled={undoing} onClick={() => onUndo(undo)}>Undo</Button>
        </div>)}
    </div>}
    {undoProblem && <p className="deck-unsent" role="alert">{undoProblem}</p>}
    {unsent && <p className="deck-unsent" role="alert">
      <span>{unsentText(unsent, errors.get(unsent.key)?.unconfirmed)}</span>
      <Button variant="link" disabled={dictating} onClick={() => onShow(unsent.key)}>Show</Button>
    </p>}
    {!held && !waiting.length && !undoProblem && !unsent && children}
  </div>;
}
