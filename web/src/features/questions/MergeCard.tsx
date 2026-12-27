import { useLayoutEffect, useRef, useState } from "react";
import type { MergeQuestion } from "../../api";
import { Button } from "../../ui/Button";
import { formatCount } from "../../ui/formatNumber";
import { AnswerField } from "./AnswerField";
import { useCardWidth, useCut, wideWidth } from "./cardFit";
import { CardFrame, isFront } from "./CardFrame";
import { CardError, type DeckCardProps } from "./DeckCard";
import { closeChoice, decisionName, mergeAndDeleteChoice, mergeChoice } from "./mergeDecision";
import { MergeFindings, type OpenFindings, type OpenList } from "./MergeFindings";
import { MergePipeline, PipelineLine, PipelineNote } from "./MergePipeline";
import { UnsentAnswer } from "./QuestionOutcome";
import { questionRef, useDraft } from "./questionsContext";
import { usePipelineJobs } from "./usePipelineJobs";
import "./merge.css";

/** What the user opened on the card. */
type View = { pipeline: boolean; text: boolean; findings: OpenFindings };
const folded: View = { pipeline: false, text: false, findings: {} };

/** Pixels left above the findings the pipeline leads to. */
const gapAbove = 8;

function GitLabLink({ merge }: Pick<MergeQuestion, "merge">) {
  return <a href={merge.url} target="_blank" rel="noreferrer">!{merge.iid} in GitLab <span aria-hidden="true">↗</span></a>;
}

function Decisions({ merge, disabled, onChoose }: { merge: MergeQuestion["merge"]; disabled: boolean; onChoose: (choice: number) => void }) {
  return <div className="merge-decisions">
    {merge.can_decide ? [closeChoice, mergeChoice, mergeAndDeleteChoice].map(choice =>
      <button type="button" key={choice} data-choice={choice} disabled={disabled} onClick={() => onChoose(choice)}>{decisionName(choice)}</button>)
      // The connected token only reads, so GitLab itself takes the decision.
      : <a href={merge.url} target="_blank" rel="noreferrer">Open in GitLab</a>}
  </div>;
}

/** The card of a merge request: what it changes, its checks, and the decision. */
export function MergeCard({ question, position, missed, width, room, onWidth, body, onUnfold, disabled, error, voice, onChoose, onSend, onRetry }: DeckCardProps & { question: MergeQuestion }) {
  const { merge } = question;
  const front = isFront(position);
  const card = useRef<HTMLElement>(null);
  const [draft] = useDraft(questionRef(question));
  const [opened, setOpened] = useState(folded);
  const view = position.unfolded ? opened : folded;
  // The next card is read ahead, so it comes to the front at its width.
  const read = usePipelineJobs(question, !missed && (position.place === 0 || position.place === 1));
  const wide = view.pipeline || Object.keys(view.findings).length > 0;
  const content = [error, merge.sha, read.failed, read.jobs !== undefined].join();
  const cut = useCut(card, body, position.unfolded, content);
  useCardWidth(card, body, { width: wide ? wideWidth : width, unfolded: position.unfolded, content, room, onChoose: onWidth });

  const change = (part: Partial<View>) => {
    const next = { ...view, ...part };
    const unfolded = next.pipeline || next.text || Object.keys(next.findings).length > 0;
    if (!unfolded && body.current) body.current.scrollTop = 0;
    setOpened(next);
    onUnfold(unfolded);
  };
  const openFindings = (job: string, open?: OpenList) => {
    const { [job]: _, ...others } = view.findings;
    change({ findings: open ? { ...others, [job]: open } : others });
  };
  // A failed job of the pipeline leads to its findings below.
  const [wanted, setWanted] = useState<string>();
  useLayoutEffect(() => {
    const pane = body.current;
    if (!wanted || !pane) return;
    const section = Array.from(pane.querySelectorAll<HTMLElement>("[data-job]")).find(part => part.dataset.job === wanted);
    if (section) pane.scrollTop = section.offsetTop - pane.offsetTop - gapAbove;
    setWanted(undefined);
  }, [wanted, body]);

  const answered = draft.choice > 0 ? decisionName(draft.choice) : draft.text.trim();
  if (missed) return <CardFrame card={card} shown={question} position={position} mark="Changed before your answer">
    <div className="deck-body" ref={body} tabIndex={0}>
      <h2 dir="auto">{question.question}</h2>
      <div className="merge-facts"><GitLabLink merge={merge} /></div>
      <UnsentAnswer target={questionRef(question)} name={choice => choice ? decisionName(choice) : undefined} />
    </div>
  </CardFrame>;
  const reports = read.jobs?.jobs.filter(job => job.code_quality) ?? [];
  const texts = [["What changes", merge.done], ["How it was tested", merge.checked], ["What to look at", merge.attention]];
  return <CardFrame card={card} shown={question} position={position} mark="Ready to merge" tone="success">
    <div className="deck-body" ref={body} tabIndex={0}>
      <h2 dir="auto">{question.question}</h2>
      {error && <CardError answered={answered} error={error} disabled={disabled} onRetry={onRetry} />}
      <div className="merge-facts">
        <GitLabLink merge={merge} />
        <span>{formatCount(merge.files, "file")} · +{merge.additions} −{merge.deletions}</span>
        <span className="merge-branches">{merge.source_branch} → {merge.target_branch}</span>
        <PipelineLine pipeline={merge.pipeline} open={view.pipeline} onToggle={() => change({ pipeline: !view.pipeline })} />
      </div>
      {view.pipeline && merge.pipeline && <MergePipeline pipeline={merge.pipeline} read={read}
        onFindings={job => { openFindings(job, { all: true, rows: view.findings[job]?.rows ?? [] }); setWanted(job); }} />}
      {/* Only a failed job has findings. */}
      {!view.pipeline && !read.jobs && Boolean(merge.pipeline?.optional_failed) && <PipelineNote read={read} />}
      {reports.map(job => <MergeFindings key={job.name} job={job} open={view.findings[job.name]} onOpen={open => openFindings(job.name, open)} />)}
      <div className="deck-why">
        {texts.map(([title, text]) => text && <section key={title}><h3>{title}</h3><p className="deck-clip" dir="auto">{text}</p></section>)}
      </div>
      {!wide && (cut || view.text) && <Button variant="secondary" className="deck-unfold" aria-expanded={view.text}
        onClick={() => change({ text: !view.text })}>{view.text ? "Collapse" : "Expand"}</Button>}
    </div>
    <Decisions merge={merge} disabled={disabled} onChoose={onChoose} />
    <AnswerField question={question} label="Return to agent with a comment" placeholder="Return with a comment" active={front} voice={voice} onSend={onSend} />
  </CardFrame>;
}
