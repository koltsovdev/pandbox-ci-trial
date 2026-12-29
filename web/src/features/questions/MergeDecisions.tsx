import type { MergeQuestion } from "../../api";
import { closeChoice, decisionName, mergeAndDeleteChoice, mergeChoice, mergeLabels } from "./mergeDecision";

export function MergeDecisions({ merge, disabled, onChoose }: { merge: MergeQuestion["merge"]; disabled: boolean; onChoose: (choice: number) => void }) {
  return <div className="merge-decisions">
    {merge.can_decide ? [closeChoice, mergeChoice, mergeAndDeleteChoice].map(choice =>
      <button type="button" key={choice} data-choice={choice} disabled={disabled} aria-keyshortcuts={disabled ? undefined : String(choice)}
        onClick={() => onChoose(choice)}>
        {!disabled && <span className="deck-option-number" aria-hidden="true">{choice}</span>}
        {decisionName(choice)}
      </button>)
      // The connected token only reads, so the host itself takes the decision.
      : <a href={merge.url} target="_blank" rel="noreferrer">Open in {mergeLabels(merge.host).site}</a>}
  </div>;
}
