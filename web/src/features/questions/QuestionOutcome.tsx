import type { QuestionAction } from "../../api";
import { Button } from "../../ui/Button";
import { optionName } from "./answers";
import { actionAnswer, decisionName } from "./mergeDecision";
import { useDraft, useQuestions, type QuestionRef } from "./questionsContext";
import "./questions.css";

export type Outcome = { state: string; choice?: number; choice_label?: string; answer?: string; close_reason?: string; last_action?: QuestionAction };

/** An option as it was chosen: the two answers of a yes/no question have no number. */
function chosen(choice: number, label: string) {
  const name = optionName(label);
  return name === label ? `${choice}. ${label}` : name;
}

export function chosenOption(options: readonly { label: string }[], choice: number) {
  const label = options[choice - 1]?.label;
  return label && chosen(choice, label);
}

/** What became of a question. Only an answer is the user's decision. */
export function QuestionOutcome({ outcome }: { outcome: Outcome }) {
  const decision = outcome.last_action;
  if (decision?.kind === "merge_decision") {
    const name = decisionName(actionAnswer(decision).choice) ?? "Decision";
    const status = decision.reason_code === "outcome_unconfirmed" ? "outcome unknown"
      : decision.state === "executed" ? "completed" : decision.state === "cancelled" ? "cancelled" : "not carried out";
    return <>
      <p className="question-comment" dir="auto">{name}: {status}. {decision.reason || outcome.close_reason}</p>
      {decision.text && <p className="question-comment" dir="auto">{decision.text}</p>}
    </>;
  }
  switch (outcome.state) {
    case "answered": return <>
      {outcome.choice && outcome.choice_label
        ? <p className="question-decision" dir="auto">{chosen(outcome.choice, outcome.choice_label)}</p> : null}
      {outcome.answer && <p className={outcome.choice ? "question-comment" : "question-decision"} dir="auto">{outcome.answer}</p>}
    </>;
    case "withdrawn":
    case "room_closed": {
      const action = outcome.last_action;
      const withdrawn = outcome.state === "withdrawn";
      return <>
        {withdrawn && <p className="question-comment" dir="auto">Closed by the agent{outcome.close_reason ? `: ${outcome.close_reason}` : "."}</p>}
        {action?.state === "failed" ? <>
          <p className="question-comment" dir="auto">{!withdrawn && "The chat closed. "}Your answer was not sent. {action.reason}</p>
          {action.choice && action.choice_label && <p className="question-comment" dir="auto">{chosen(action.choice, action.choice_label)}</p>}
          {action.text && <p className="question-comment" dir="auto">{action.text}</p>}
        </> : !withdrawn && <p className="question-comment">Closed with its chat, without an answer.</p>}
      </>;
    }
    default: return null;
  }
}

/** The answer the user prepared for a card that left before it was sent. */
export function UnsentAnswer({ target, name }: { target: QuestionRef; name: (choice: number) => string | undefined }) {
  const [{ choice, text }] = useDraft(target);
  const { dismiss } = useQuestions();
  if (!choice && !text.trim()) return null;
  const label = name(choice);
  return <div className="question-unsent" data-own-gestures>
    <p className="question-note">Your answer was not sent:</p>
    {label && <p className="question-comment" dir="auto">{label}</p>}
    {text.trim() && <p className="question-comment" dir="auto">{text.trim()}</p>}
    <Button variant="link" className="question-link" onClick={() => dismiss(target)}>Dismiss</Button>
  </div>;
}
