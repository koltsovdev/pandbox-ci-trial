import type { MergeQuestion } from "../../api";
import { closeChoice, decisionName, mergeAndDeleteChoice, mergeChoice } from "./mergeDecision";

export function MergeDecisions({ merge, disabled, onChoose }: { merge: MergeQuestion["merge"]; disabled: boolean; onChoose: (choice: number) => void }) {
  return <div className="merge-decisions">
    {merge.can_decide ? [closeChoice, mergeChoice, mergeAndDeleteChoice].map(choice =>
      <button type="button" key={choice} data-choice={choice} disabled={disabled} onClick={() => onChoose(choice)}>{decisionName(choice)}</button>)
      // The connected token only reads, so GitLab itself takes the decision.
      : <a href={merge.url} target="_blank" rel="noreferrer">Open in GitLab</a>}
  </div>;
}
