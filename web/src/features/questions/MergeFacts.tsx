import type { MergeQuestion } from "../../api";
import { formatCount } from "../../ui/formatNumber";
import { PipelineLine } from "./MergePipeline";

export function GitLabLink({ merge }: Pick<MergeQuestion, "merge">) {
  return <a href={merge.url} target="_blank" rel="noreferrer">!{merge.iid} in GitLab <span aria-hidden="true">↗</span></a>;
}

export function MergeFacts({ merge, open, onToggle }: {
  merge: MergeQuestion["merge"]; open: boolean; onToggle: () => void;
}) {
  return <div className="merge-facts">
    <GitLabLink merge={merge} />
    <span>{formatCount(merge.files, "file")} · +{merge.additions} −{merge.deletions}</span>
    <span className="merge-branches">{merge.source_branch} → {merge.target_branch}</span>
    <PipelineLine pipeline={merge.pipeline} open={open} onToggle={onToggle} />
  </div>;
}

export function MergeSummary({ merge }: Pick<MergeQuestion, "merge">) {
  const texts = [["What changes", merge.done], ["How it was tested", merge.checked], ["What to look at", merge.attention]];
  return <div className="deck-why">
    {texts.map(([title, text]) => text && <section key={title}><h3>{title}</h3><p className="deck-clip" dir="auto">{text}</p></section>)}
  </div>;
}
