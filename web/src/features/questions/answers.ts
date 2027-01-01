import { APIError, type QuestionForm } from "../../api";
import { formatNumber } from "../../ui/formatNumber";
import { isAuthInterruption, resourceError } from "../auth/authOutcome";

/** Older servers omit answer_max_chars and count UTF-8 bytes. */
const answerByteLimit = 4096;
const showRemainingAt = 0.8;
const encoder = new TextEncoder();

/** What is left of the limit, in characters of this text; undefined while the limit is far. */
export function answerRoom(text: string, maxChars?: number): number | undefined {
  const trimmed = text.trim();
  if (maxChars !== undefined) {
    if (trimmed.length < maxChars * showRemainingAt) return;
    const count = Array.from(trimmed).length;
    return count < maxChars * showRemainingAt ? undefined : maxChars - count;
  }
  const bytes = encoder.encode(trimmed).length;
  if (bytes < answerByteLimit * showRemainingAt) return;
  const room = (answerByteLimit - bytes) * trimmed.length / bytes;
  return room < 0 ? Math.floor(room) : Math.trunc(room);
}

/** The numbers of the two options of a yes/no question. */
export const yes = 1;
export const no = 2;

/** V1 accepts two options only as yes and no, in this order. */
export function isYesNo({ options }: Pick<QuestionForm, "options">) {
  return options.length === 2;
}

/** The stored labels of a yes/no question are English words for the agent. */
export function optionName(label: string) {
  return label === "yes" ? "Yes" : label === "no" ? "No" : label;
}

export function effort(hours: number) {
  return `${hours ? "≈ " : ""}${formatNumber(hours)} h`;
}

// The answer may have arrived although its reply did not.
const unconfirmed = "Pandbox could not confirm the answer. Send the same answer again to check.";

/** Whether V1 may have taken the answer: only its own refusal says that it did not. */
export function isUnconfirmed(reason: unknown) {
  return !isAuthInterruption(reason) && !(reason instanceof APIError && reason.status < 500);
}

export function answerProblem(reason: unknown, fallback = "The answer could not be sent.") {
  if (isAuthInterruption(reason)) return "Your answer was not sent.";
  if (reason instanceof APIError) switch (reason.code) {
    case "question_closed": return "This question is already closed. Your answer was not sent.";
    case "conversation_unconfirmed": return unconfirmed;
    case "inbox_full": return "Too many messages are waiting for this agent. Try again in a moment.";
    case "conversation_not_active": return "This chat does not take messages now. The question stays open.";
  }
  if (isUnconfirmed(reason)) return unconfirmed;
  return resourceError(reason, fallback);
}
