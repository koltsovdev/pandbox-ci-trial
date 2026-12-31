import { useCallback, useState } from "react";
import type { MergeQuestion } from "../../api";
import { isMerge, mergeAndDeleteChoice, mergeChoice, type OpenCard } from "./mergeDecision";
import { keyOf, type QuestionAnswer } from "./questionsContext";

/** The box "Delete after merge": whether the card has it, and whether it is on.
 * It is gone once the branch turned out to stay while the card was shown. */
export type BranchBox = { offered: boolean; on: boolean; gone?: boolean };

/** An older V1 does not say, and its cards had the choice. */
export const offersBranch = ({ merge }: MergeQuestion) => merge.can_delete_branch !== false;

const sameRepository = (a: MergeQuestion, b: MergeQuestion) =>
  a.merge.project !== undefined && a.merge.project === b.merge.project && a.merge.host === b.merge.host;

/** Which way each box stands. `decisions` are the user's own that V1 has not
 * confirmed yet, oldest first: the next card can open before the list that
 * knows about them. */
export function useBranchBoxes(decisions: readonly { question: OpenCard; answer: QuestionAnswer }[]) {
  const [turned, setTurned] = useState<ReadonlyMap<string, boolean>>(() => new Map());
  const turnBranch = useCallback((question: MergeQuestion, on: boolean) =>
    setTurned(previous => new Map(previous).set(keyOf(question), on)), []);
  const keepBoxes = useCallback((waiting: ReadonlyMap<string, unknown>) => setTurned(previous => {
    const kept = new Map([...previous].filter(([key]) => waiting.has(key)));
    return kept.size === previous.size ? previous : kept;
  }), []);
  const deletesBranch = useCallback((question: MergeQuestion) => {
    const own = turned.get(keyOf(question));
    if (own !== undefined) return own;
    const latest = decisions.filter(({ question: other, answer: { choice } }) => isMerge(other) && offersBranch(other)
      && sameRepository(other, question) && (choice === mergeChoice || choice === mergeAndDeleteChoice)).at(-1);
    return latest ? latest.answer.choice === mergeAndDeleteChoice : question.merge.delete_branch === true;
  }, [turned, decisions]);
  return { deletesBranch, turnBranch, keepBoxes };
}
