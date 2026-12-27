import { Button } from "../../ui/Button";
import { DateTime } from "../../ui/DateTime";
import { QuestionOutcome, UnsentAnswer } from "../questions/QuestionOutcome";
import { questionKey, useQuestions } from "../questions/questionsContext";
import { Card } from "./HistoryCard";
import { numberField, questionNumber, textField, type HistoryRow } from "./rows";

/** A question in the feed: its state, and the way to its card on the Questions page. */
export function QuestionRow({ row, active }: { row: HistoryRow; active: boolean }) {
  const { away, errors, show } = useQuestions();
  const { event } = row;
  const last = row.updates.at(-1) ?? event;
  const phase = textField(last.data, "phase") ?? "asked";
  const target = { conversation: event.conversation_id, number: questionNumber(event.data) ?? 0 };
  const key = questionKey(target);
  const open = phase === "asked";
  const time = <DateTime value={last.at} style="time" showZone={false} seconds={false} />;
  const closed = !active ? "This chat does not take messages now." : undefined;
  const status = !open ? <>{phase === "answered" ? "Answered" : "Closed"} {time}</>
    : away.has(key) ? "Sending your answer…" : errors.has(key) ? "Your answer may not have been sent" : "Open";
  return <Card title="Question" status={status}>
    <div className="question-row">
      <p className="question-text" dir="auto">{textField(event.data, "question")}</p>
      {open && !closed && !away.has(key) && <Button appearance="compact" onClick={() => show(target.number)}>Answer</Button>}
    </div>
    {open ? closed && <p className="question-note">{closed}</p> : <>
      <QuestionOutcome outcome={{
        state: phase, choice: numberField(last.data, "choice"), choice_label: textField(last.data, "choice_label"),
        answer: textField(last.data, "answer"), close_reason: textField(last.data, "close_reason"),
      }} />
      {!away.has(key) && <UnsentAnswer target={target} options={Array.isArray(event.data?.options)
        ? event.data.options.map(option => ({ label: textField(option, "label") ?? "" })) : []} />}
    </>}
  </Card>;
}
