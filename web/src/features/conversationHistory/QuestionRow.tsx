import type { ReactNode } from "react";
import { Button } from "../../ui/Button";
import { DateTime } from "../../ui/DateTime";
import { decisionName, mergeLabels } from "../questions/mergeDecision";
import { chosenOption, QuestionOutcome, UnsentAnswer } from "../questions/QuestionOutcome";
import { keyOf, questionKey, undoFailedMessage, useQuestions, type AnswerError } from "../questions/questionsContext";
import { Card } from "./HistoryCard";
import { numberField, questionNumber, textField, type HistoryRow } from "./rows";

function useCardRow(row: HistoryRow) {
  const questions = useQuestions();
  const last = row.updates.at(-1) ?? row.event;
  const target = { conversation: row.event.conversation_id, number: questionNumber(row.event.data) ?? 0 };
  const key = questionKey(target);
  return { ...questions, last, target, key, away: questions.away.has(key), error: questions.errors.get(key),
    time: <DateTime value={last.at} style="time" showZone={false} seconds={false} /> };
}

const notSent = ({ unconfirmed }: AnswerError) => unconfirmed ? "may not have been sent" : "was not sent";
const inactive = <p className="question-note">This chat does not take messages now.</p>;

type Props = { row: HistoryRow; active: boolean; paired?: boolean };

/** A question in the feed: its state, and the way to its card on the Questions page. */
export function QuestionRow(props: Props) {
  return textField(props.row.event.data, "merge_url") ? <MergeRow {...props} /> : <AskedRow {...props} />;
}

function AskedRow({ row, active, paired }: Props) {
  const { last, target, away, error, time, show } = useCardRow(row);
  const { event } = row;
  const phase = textField(last.data, "phase") ?? "asked";
  const open = phase === "asked";
  const status = !open ? <>{phase === "answered" ? "Answered" : "Closed"} {time}</>
    : away ? "Sending your answer…" : error ? `Your answer ${notSent(error)}` : "Open";
  return <Card title="Question" status={status}>
    <div className="question-row">
      <p className="question-text" dir="auto">{textField(event.data, "question")}</p>
      {open && active && !away && <Button appearance="compact" onClick={() => show(target.number)}>Answer</Button>}
    </div>
    {open ? !active && inactive : <>
      {(!paired || phase !== "answered") && <QuestionOutcome outcome={{
        state: phase, choice: numberField(last.data, "choice"), choice_label: textField(last.data, "choice_label"),
        answer: textField(last.data, "answer"), close_reason: textField(last.data, "close_reason"),
      }} />}
      {!away && <UnsentAnswer target={target} name={choice => chosenOption(Array.isArray(event.data?.options)
        ? event.data.options.map(option => ({ label: textField(option, "label") ?? "" })) : [], choice)} />}
    </>}
  </Card>;
}

/** What each phase of a merge request means for the user. */
const mergePhases: Record<string, string> = {
  checks: "Checks are running",
  open: "Ready to merge",
  merged: "Merged",
  closed: "Closed",
  returned: "Returned to the agent",
  draft: "Back to draft",
  lost: "Pandbox cannot read it",
  withdrawn: "Closed by the agent",
  room_closed: "Closed with its chat",
};

function MergeRow({ row, active, paired }: Props) {
  const { last, target, key, away, error, missed, time, show, waiting, undoProblem, lateUndoKey } = useCardRow(row);
  const phase = textField(last.data, "phase") ?? "";
  const open = phase === "open";
  const waits = open || phase === "checks";
  // History events carry the link, including before the first read of the request.
  const url = textField(last.data, "merge_url") ?? textField(row.event.data, "merge_url");
  const labels = mergeLabels(/^https:\/\/github\.com\//i.test(url ?? "") ? "github" : undefined);
  const name = phase === "failed" ? `${labels.checks} failed` : mergePhases[phase] ?? phase;
  const decision = waits && waiting.find(item => item.key === key);
  const status: ReactNode = !waits ? <>{name} {time}</>
    : decision ? decision.status
    : open && away ? "Sending your decision…" : open && error ? `Your decision ${notSent(error)}` : name;
  const notice = decision ? decision.undoFailed && undoFailedMessage : waits && lateUndoKey === key && undoProblem;
  const comment = (paired ? undefined : textField(last.data, "answer")) ?? textField(last.data, "close_reason");
  return <Card title={labels.request} status={status}>
    <div className="question-row">
      <a className="question-text" dir="auto" href={url} target="_blank" rel="noreferrer">{textField(last.data, "question")}</a>
      {decision && <Button appearance="compact" variant="secondary" disabled={decision.undoing} onClick={() => void decision.undo()}>Undo</Button>}
      {open && active && !away && <Button appearance="compact" onClick={() => show(target.number)}>Decide</Button>}
    </div>
    {notice && <p className="question-note" role="alert">{notice}</p>}
    {waits && !active && inactive}
    {comment && <p className="question-comment" dir="auto">{comment}</p>}
    {missed.some(question => keyOf(question) === key) && <UnsentAnswer target={target} name={choice => choice ? decisionName(choice) : undefined} />}
  </Card>;
}
