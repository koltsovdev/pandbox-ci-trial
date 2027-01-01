import { numberField, objectField, questionNumber, textField, type HistoryRow } from "./rows";

type Fields = Record<string, unknown>;
type Mark = number | "check" | "cross" | "merge" | "back";
type Line = { label?: string; mark?: Mark; tone?: "success" | "danger"; detail?: string };

export type AnswerCell = Line & {
  number: number;
  update: boolean;
  question?: string;
  comment?: string;
  original: string;
};

function decisionLine(decision: Fields, request?: string): Line | undefined {
  if (!request) switch (decision.type) {
    case "choice": {
      const mark = numberField(decision, "choice");
      const label = textField(decision, "choice_label");
      return mark && label ? { mark, label } : undefined;
    }
    case "yes": return { mark: "check", label: "Yes" };
    case "no": return { mark: "cross", label: "No" };
    case "own": return textField(decision, "comment") ? {} : undefined;
    default: return;
  }
  switch (decision.type) {
    case "merge": {
      const target = textField(decision, "target_branch");
      const source = decision.source_branch;
      if (!target || source !== "delete" && source !== "keep") return;
      return { mark: "merge", tone: "success", label: `Merged ${request}`,
        detail: `into ${target}, branch ${source === "delete" ? "to be deleted" : "kept"}` };
    }
    case "close": return { mark: "cross", tone: "danger", label: `Closed ${request}` };
    case "return": return { mark: "back", label: `Returned ${request}` };
  }
}

function pipelineLine(update: Fields, name: string): Line | undefined {
  const more = update.failed_jobs_more === true;
  switch (update.status) {
    case "success": {
      const count = numberField(update, "optional_failed_count") ?? 0;
      const jobs = count === 1 && !more ? "job" : "jobs";
      const detail = count ? ` · ${count}${more ? " or more" : ""} optional ${jobs} failed` : "";
      return { mark: "check", tone: "success", label: `${name} passed${detail}` };
    }
    case "failed": {
      const first = Array.isArray(update.failed_jobs) && update.failed_jobs[0];
      const count = numberField(update, "failed_jobs_count") ?? 0;
      const rest = count > 1 ? ` +${count - 1}${more ? " or more" : ""}` : more ? ", possibly others" : "";
      const detail = typeof first === "string" ? ` · ${first}${rest}` : "";
      return { mark: "cross", tone: "danger", label: `${name} failed${detail}` };
    }
    case "canceled": case "skipped": return { label: `${name} ${update.status}` };
    case "manual": return { label: `${name} finished with manual jobs left` };
  }
}

function updateLine(update: Fields, github: boolean): Line | undefined {
  const site = github ? "GitHub" : "GitLab";
  const checks = github ? "Checks" : "Pipeline";
  const target = textField(update, "target_branch");
  switch (update.type) {
    case "merged": return { mark: "merge", tone: "success", label: `Merged on ${site}` };
    case "closed": return { mark: "cross", tone: "danger", label: `Closed on ${site}` };
    case "pipeline": return target ? pipelineLine(update, `${checks} of ${target}`) : undefined;
    case "no_pipeline": return target ? { label: `No ${checks.toLowerCase()} of ${target}` } : undefined;
    case "failed":
      if (update.status === "canceled") return { label: `${checks} canceled · no longer waits for you` };
      if (update.status === "failed") return { mark: "cross", tone: "danger", label: `${checks} failed · no longer waits for you` };
      return;
    case "draft": return { label: "It is a draft · no longer waits for you" };
    case "stopped_watching": return { label: update.reason_code === "decision_unknown"
      ? "Pandbox stopped watching it · the result of your decision is unknown" : "Pandbox stopped watching it" };
  }
}

export function answerCell({ event, updates }: HistoryRow): AnswerCell | undefined {
  if (event.type !== "user.input" || updates.some(item => item.type === "message.edited")) return;
  const { data } = event;
  const number = questionNumber(data);
  const card = objectField(data, "card");
  const original = textField(data, "text");
  if (!number || !card || original === undefined) return;
  if ((data?.decision !== undefined) === (data?.update !== undefined)) return;
  const github = card.host === "github";
  const reference = numberField(card, "reference");
  const request = card.kind === "merge_request" && reference ? `${github ? "PR" : "MR"} ${reference}` : undefined;
  const question = textField(card, "text");
  if (!request && (card.kind !== "question" || !question)) return;
  const update = objectField(data, "update");
  if (update && request) {
    const line = updateLine(update, github);
    if (line) return { ...line, number, original, update: true, label: `${request} · ${line.label}` };
  }
  const decision = objectField(data, "decision");
  if (!decision) return;
  const line = decisionLine(decision, request);
  if (line) return { ...line, number, original, update: false, comment: textField(decision, "comment"),
    question: question && card.truncated === true ? question + "…" : question };
}
