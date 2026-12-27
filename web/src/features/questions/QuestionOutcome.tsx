import { Button } from "../../ui/Button";
import { optionName } from "./answers";
import { useDraft, useQuestions, type QuestionRef } from "./questionsContext";
import "./questions.css";

export type Outcome = { state: string; choice?: number; choice_label?: string; answer?: string; close_reason?: string };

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
  switch (outcome.state) {
    case "answered": return <>
      {outcome.choice && outcome.choice_label
        ? <p className="question-decision" dir="auto">{chosen(outcome.choice, outcome.choice_label)}</p> : null}
      {outcome.answer && <p className={outcome.choice ? "question-comment" : "question-decision"} dir="auto">{outcome.answer}</p>}
    </>;
    case "withdrawn": return <p className="question-comment" dir="auto">Closed by the agent{outcome.close_reason ? `: ${outcome.close_reason}` : "."}</p>;
    case "room_closed": return <p className="question-comment">Closed with its chat, without an answer.</p>;
    default: return null;
  }
}

/** The answer the user prepared for a card that left before it was sent. */
export function UnsentAnswer({ target, name }: { target: QuestionRef; name: (choice: number) => string | undefined }) {
  const [{ choice, text }] = useDraft(target);
  const { dismiss } = useQuestions();
  if (!choice && !text.trim()) return null;
  const label = name(choice);
  return <div className="question-unsent">
    <p className="question-note">Your answer was not sent:</p>
    {label && <p className="question-comment" dir="auto">{label}</p>}
    {text.trim() && <p className="question-comment" dir="auto">{text.trim()}</p>}
    <Button variant="link" className="question-link" onClick={() => dismiss(target)}>Dismiss</Button>
  </div>;
}
