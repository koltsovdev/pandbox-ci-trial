import { useRef, useState } from "react";
import type { MergeQuestion } from "../../api";
import { Button } from "../../ui/Button";
import { AnswerField } from "./AnswerField";
import type { BranchBox } from "./branchBox";
import { useCardWidth, useCut, wideWidth } from "./cardFit";
import { CardFrame, isFront } from "./CardFrame";
import { CardError, type DeckCardProps } from "./DeckCard";
import { decisionName, isWaiting, mergeLabels, waitingLabel } from "./mergeDecision";
import { MergeDecisions } from "./MergeDecisions";
import { RequestLink, MergeFacts, MergeSummary } from "./MergeFacts";
import { MergeReports, useFindingTarget, type OpenFindings } from "./MergeFindings";
import { UnsentAnswer } from "./QuestionOutcome";
import { keyOf, questionRef, useQuestions } from "./questionsContext";
import { usePipelineJobs } from "./usePipelineJobs";
import "./merge.css";

/** What the user opened on the card. */
type View = { pipeline: boolean; text: boolean; findings: OpenFindings };
const folded: View = { pipeline: false, text: false, findings: {} };

/** The card of a merge request: what it changes, its checks, and the decision. */
export function MergeCard({ question, position, missed, pending, width, room, onWidth, body, onUnfold, disabled, error, voice, onChoose, onSend, onRetry, box, onTurn }: DeckCardProps & {
  question: MergeQuestion; box: BranchBox; onTurn: (on: boolean) => void;
}) {
  const { merge } = question;
  const front = isFront(position);
  const card = useRef<HTMLElement>(null);
  const attempt = useQuestions().errors.get(keyOf(question))?.check?.answer;
  const [opened, setOpened] = useState(folded);
  const view = position.unfolded ? opened : folded;
  // The next card is read ahead, so it comes to the front at its width.
  const read = usePipelineJobs(question, !missed && (position.place === 0 || position.place === 1));
  const wide = view.pipeline || Object.keys(view.findings).length > 0;
  const expired = !pending && !error && question.last_action?.reason_code === "decision_expired" ? question.last_action.reason : undefined;
  const content = [error, expired, merge.sha, read.failed, read.jobs !== undefined].join();
  const cut = useCut(card, body, position.unfolded, content);
  useCardWidth(card, body, { width: wide ? wideWidth : width, unfolded: position.unfolded, content, room, onChoose: onWidth });

  const change = (part: Partial<View>) => {
    const next = { ...view, ...part };
    const unfolded = next.pipeline || next.text || Object.keys(next.findings).length > 0;
    if (!unfolded && body.current) body.current.scrollTop = 0;
    setOpened(next);
    onUnfold(unfolded);
  };
  const setWanted = useFindingTarget(body);

  const answered = attempt && (attempt.choice > 0 ? decisionName(attempt.choice) : attempt.text);
  if (missed) return <CardFrame card={card} shown={question} position={position} mark="Changed before your answer">
    <div className="deck-body" ref={body} tabIndex={0}>
      <h2 dir="auto">{question.question}</h2>
      <div className="merge-facts"><RequestLink merge={merge} /></div>
      <UnsentAnswer target={questionRef(question)} name={choice => choice ? decisionName(choice) : undefined} />
    </div>
  </CardFrame>;
  const labels = mergeLabels(merge.host);
  const status = pending?.state === "checking" ? `Checking with ${labels.site}`
    : pending?.state === "executing" ? "Applying the decision"
    : isWaiting(pending) ? waitingLabel(merge.host) : pending ? "Decision pending" : "Ready to merge";
  return <CardFrame card={card} shown={question} position={position} mark={status} tone={pending ? "warning" : "success"}>
    <div className="deck-body" ref={body} tabIndex={0}>
      <h2 dir="auto">{question.question}</h2>
      {expired && <p className="question-note" role="status">{expired}</p>}
      {error && <CardError answered={onRetry ? answered : undefined} error={error} disabled={disabled} onRetry={onRetry} />}
      <MergeFacts merge={merge} box={box} disabled={disabled} onTurn={onTurn}
        open={view.pipeline} onToggle={() => change({ pipeline: !view.pipeline })} />
      <MergeReports labels={labels} pipeline={merge.pipeline} expanded={view.pipeline} read={read}
        findings={view.findings} onChange={findings => change({ findings })} onTarget={setWanted} />
      <MergeSummary merge={merge} />
      {!wide && (cut || view.text) && <Button variant="secondary" className="deck-unfold" aria-expanded={view.text}
        onClick={() => change({ text: !view.text })}>{view.text ? "Collapse" : "Expand"}</Button>}
    </div>
    <MergeDecisions merge={merge} deletes={box.offered ? box.on : undefined} disabled={disabled} onChoose={onChoose} />
    <AnswerField question={question} label="Return to agent with a comment" placeholder="Return with a comment" active={front} pending={Boolean(pending)} voice={voice} onSend={onSend} />
  </CardFrame>;
}
