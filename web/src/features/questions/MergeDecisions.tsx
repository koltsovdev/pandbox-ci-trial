import type { MergeQuestion } from "../../api";
import { closeChoice, mergeChoice, mergeLabels } from "./mergeDecision";

/** `deletes` is undefined on a card that never had the box for the branch. */
export function MergeDecisions({ merge, deletes, disabled, onChoose }: {
  merge: MergeQuestion["merge"]; deletes?: boolean; disabled: boolean; onChoose: (choice: number) => void;
}) {
  const labels = mergeLabels(merge.host);
  // The connected token only reads, so the host itself takes the decision.
  if (!merge.can_decide) return <div className="merge-decisions">
    <a href={merge.url} target="_blank" rel="noreferrer">Open in {labels.site}</a>
  </div>;
  return <div className="merge-decisions">
    {[closeChoice, mergeChoice].map(choice =>
      <button type="button" key={choice} data-choice={choice} disabled={disabled} aria-keyshortcuts={disabled ? undefined : String(choice)}
        onClick={() => onChoose(choice)}>
        {!disabled && <span className="deck-option-number" aria-hidden="true">{choice}</span>}
        {choice === closeChoice ? `Close ${labels.request.toLowerCase()}` : <MergeWords deletes={deletes} />}
      </button>)}
  </div>;
}

/** Merge says what it will do. The width of the card decides between one line
 * and two, and a narrow card keeps the room for the second one. */
function MergeWords({ deletes }: { deletes?: boolean }) {
  if (deletes === undefined) return "Merge";
  return <span className="merge-words" data-deletes={deletes ? "on" : "off"}>
    Merge{deletes && <span> &amp; delete branch</span>} <small aria-hidden={!deletes || undefined}>and delete branch</small>
  </span>;
}
