import { useLayoutEffect, useRef } from "react";
import type { MergeQuestion } from "../../api";
import { Checkbox } from "../../ui/Checkbox";
import { formatCount } from "../../ui/formatNumber";
import type { BranchBox } from "./branchBox";
import { branchKey, mergeLabels } from "./mergeDecision";
import { PipelineLine } from "./MergePipeline";

export function RequestLink({ merge }: Pick<MergeQuestion, "merge">) {
  const { prefix, site } = mergeLabels(merge.host);
  return <a href={merge.url} target="_blank" rel="noreferrer">{prefix}{merge.iid} in {site} <span aria-hidden="true">↗</span></a>;
}

export function MergeFacts({ merge, box, disabled, open, onTurn, onToggle }: {
  merge: MergeQuestion["merge"]; box: BranchBox; disabled: boolean; open: boolean; onTurn: (on: boolean) => void; onToggle: () => void;
}) {
  return <div className="merge-facts">
    <RequestLink merge={merge} />
    <span>{formatCount(merge.files, "file")} · +{merge.additions} −{merge.deletions}</span>
    <span className="merge-branches">{merge.source_branch} → {merge.target_branch}</span>
    {box.offered && merge.can_decide && <DeleteBranch branch={merge.source_branch} on={box.on} gone={box.gone} disabled={disabled} onTurn={onTurn} />}
    {merge.merge_method && <span>{merge.merge_method === "squash" ? "Squash" : "Rebase"}</span>}
    <PipelineLine labels={mergeLabels(merge.host)} pipeline={merge.pipeline} open={open} onToggle={onToggle} />
  </div>;
}

/** The branch can turn out to stay while the card is shown. Then the box leaves
 * its place empty, so nothing on the card moves. */
function DeleteBranch({ branch, on, gone = false, disabled, onTurn }: {
  branch: string; on: boolean; gone?: boolean; disabled: boolean; onTurn: (on: boolean) => void;
}) {
  const input = useRef<HTMLInputElement>(null);
  useLayoutEffect(() => {
    if (!gone || document.activeElement !== input.current) return;
    // The focus goes on to what follows the box and never to Merge. The hidden box
    // is not disabled: that would take the focus away before this effect.
    const checks = input.current?.closest(".merge-facts")?.querySelector<HTMLElement>(".merge-checks");
    (checks ?? input.current?.closest<HTMLElement>("[tabindex]"))?.focus({ preventScroll: true });
  }, [gone]);
  const effect = `Deletes ${branch} after the merge`;
  return <Checkbox inputRef={input} className={gone ? "merge-branch-gone" : undefined} title={`${effect} (${branchKey})`} data-branch
    checked={on} disabled={disabled} aria-hidden={gone || undefined} aria-description={effect}
    aria-keyshortcuts={disabled || gone ? undefined : String(branchKey)}
    onChange={event => onTurn(event.target.checked)} label={<span>Delete after merge</span>} />;
}

export function MergeSummary({ merge }: Pick<MergeQuestion, "merge">) {
  const texts = [["What changes", merge.done], ["How it was tested", merge.checked], ["What to look at", merge.attention]];
  return <div className="deck-why">
    {texts.map(([title, text]) => text && <section key={title}><h3>{title}</h3><p className="deck-clip" dir="auto">{text}</p></section>)}
  </div>;
}
