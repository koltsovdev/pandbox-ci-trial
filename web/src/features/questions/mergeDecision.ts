import { APIError, type MergeAction, type MergeQuestion, type PipelineJob, type Question, type QuestionAction } from "../../api";
import { answerProblem, isUnconfirmed } from "./answers";
import type { QuestionAnswer } from "./questionsContext";

export type OpenCard = Question | MergeQuestion;
export const isMerge = (card: OpenCard): card is MergeQuestion => "merge" in card;

type MergeHost = MergeQuestion["merge"]["host"];
const gitlab = {
  site: "GitLab", prefix: "!", request: "Merge request", checks: "Pipeline", passed: "Tests passed",
  manual: "Passed, manual jobs waiting", waitsForApproval: false,
  restarted: "its pipeline runs again", more: "The pipeline has more jobs in GitLab.", link: (id: number) => `#${id}`,
};
export type MergeLabels = typeof gitlab;
const github: MergeLabels = {
  site: "GitHub", prefix: "#", request: "Pull request", checks: "Checks", passed: "Checks passed",
  manual: "Checks waiting for approval", waitsForApproval: true,
  restarted: "its checks run again", more: "GitHub has more checks.", link: () => "Checks",
};

export const mergeLabels = (host: MergeHost) => host === "github" ? github : gitlab;

export const isWaiting = (action?: QuestionAction) =>
  action?.kind === "merge_decision" && action.state === "pending" && action.can_undo && Boolean(action.waiting_since);
export const waitingLabel = (host: MergeHost) => `Waiting for ${mergeLabels(host).site}`;

/** A decision travels like an answer to a question: `choice` is its place
 * here, and a text without a choice returns the merge request. */
const actions: readonly { action: MergeAction; name: string }[] = [
  { action: "return", name: "Return" },
  { action: "close", name: "Close" },
  { action: "merge", name: "Merge" },
  { action: "merge_delete_branch", name: "Merge & delete branch" },
];
export const closeChoice = 1;
export const mergeChoice = 2;
export const mergeAndDeleteChoice = 3;
/** The key that turns the box for the branch. It sends nothing. */
export const branchKey = 3;

export const decisionName = (choice: number) => actions[choice]?.name;
export const mergeAction = (choice: number) => actions[choice].action;

export function actionAnswer(action: QuestionAction): QuestionAnswer {
  const choice = action.kind === "merge_decision" ? actions.findIndex(item => item.action === action.action) : action.choice ?? 0;
  return { choice, text: action.text ?? "" };
}

export function decisionFailure(action: QuestionAction, host: MergeHost) {
  if (action.reason_code === "outcome_unconfirmed") return action.reason || `${mergeLabels(host).site} did not confirm the outcome.`;
  return action.reason || "The decision was not carried out.";
}

/** What is about to happen, while it can still be undone. */
export function decisionLabel({ merge, sandbox }: MergeQuestion, { choice, text }: QuestionAnswer) {
  const name = `${mergeLabels(merge.host).prefix}${merge.iid}`;
  switch (mergeAction(choice)) {
    case "close": return `Closing ${name}`;
    case "merge": return `Merging ${name} and keeping the branch`;
    case "merge_delete_branch": return `Merging ${name} and deleting the branch`;
    default: return `Returning ${name} to ${sandbox?.name ?? "the agent"}: ${text}`;
  }
}

export function decisionProblem(reason: unknown, host: MergeHost) {
  const labels = mergeLabels(host);
  const request = labels.request.toLowerCase();
  if (isUnconfirmed(reason)) return "Pandbox could not confirm the decision. Try again to check.";
  if (reason instanceof APIError) switch (reason.code) {
    case "decision_in_progress": return `Another decision about this ${request} is being carried out. Nothing more was done.`;
    case "question_closed": return `This ${request} is no longer waiting for you. Nothing was done.`;
    case "merge_request_changed": return `The ${request} changed or ${labels.restarted}. Nothing was done.`;
    case "merge_refused": return `${reason.message}.`;
    case "gitlab_forbidden": return `${labels.site} does not let the connected token do this. Nothing was done.`;
    case "gitlab_limited": return `${labels.site} is limiting requests right now. Try again in a minute.`;
  }
  return answerProblem(reason, "The decision could not be sent.");
}

export type JobKind = "passed" | "failed" | "optional" | "manual" | "other";
export function jobKind({ status, optional }: PipelineJob): JobKind {
  if (status === "failed") return optional ? "optional" : "failed";
  return status === "success" ? "passed" : status === "manual" ? "manual" : "other";
}

/** "45 s" or "6:14". */
export function jobTime(seconds: number) {
  return seconds < 60 ? `${seconds} s` : `${Math.floor(seconds / 60)}:${String(seconds % 60).padStart(2, "0")}`;
}

const sectionNames = ["Problem", "Impact", "Evidence", "Correction"];
const sectionStart = new RegExp(`^(${sectionNames.join("|")}):\\s*(.*)$`);
const priority = /^P\d\s*[·:–-]\s*/;

/** A finding is one text: its title, then any of the named sections. */
export function readFinding(description: string) {
  const [title = "", ...lines] = description.trim().split(/\r?\n/);
  const sections: { name?: string; text: string }[] = [];
  for (const line of lines) {
    const start = sectionStart.exec(line);
    if (start) sections.push({ name: start[1], text: start[2] });
    else if (sections.length) sections[sections.length - 1].text += `\n${line}`;
    else if (line.trim()) sections.push({ text: line });
  }
  return { title: title.replace(priority, ""), sections: sections.map(section => ({ ...section, text: section.text.trim() })).filter(section => section.text) };
}
