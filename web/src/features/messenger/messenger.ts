import type { MessengerMode, RecentConversationConfiguration } from "../../api";
import { APIError } from "../../httpError";
import type { ConversationSnapshot } from "../conversationHistory/types";

export const messengerOptions: readonly { value: MessengerMode; label: string }[] = [
  { value: "off", label: "Off" },
  { value: "project", label: "This project" },
  { value: "all", label: "All" },
];

export const projectNeedsRepository = "This project needs a repository.";

/** The position of a conversation snapshot or of a recent configuration. */
export function messengerMode(fields?: Pick<ConversationSnapshot, "messenger" | "messenger_scope"> |
  Pick<RecentConversationConfiguration, "messenger" | "messenger_scope">): MessengerMode {
  if (fields?.messenger_scope === "project") return "project";
  return fields?.messenger === true || fields?.messenger === "on" || fields?.messenger === "unsupported" ? "all" : "off";
}

const busyAgent = "Can be changed after the current turn.";

const refusals: Record<string, string> = {
  participant_turn_running: busyAgent,
  participant_turn_unknown: busyAgent,
  participant_input_pending: busyAgent,
  operation_in_progress: busyAgent,
  participant_stream_pending: busyAgent,
  participant_work_pending: "The agent still has background work. Try again when it finishes.",
  checking_background_work: "The agent still has background work. Try again when it finishes.",
  participant_start_unsettled: "The agent is starting. Try again in a moment.",
  participant_ending: "The agent is stopping. Try again in a moment.",
  participant_retiring: "The agent is stopping. Try again in a moment.",
  participant_not_ready: "The agent isn't ready. Try again in a moment.",
  messenger_sends_pending: "Messages to other sandboxes are still on their way. Try again in a moment.",
  messenger_unsupported: "This sandbox doesn't support the messenger.",
  messenger_repository_required: projectNeedsRepository,
  messenger_stale: "The messenger was changed elsewhere. The current position is shown.",
  conversation_not_active: "The conversation isn't active.",
  conversation_stopped: "The conversation has ended.",
  conversation_unconfirmed: "The change couldn't be confirmed. Check the current position and try again.",
};

/** A refused or failed change in plain words. */
export function messengerRefusal(reason: unknown) {
  if (reason instanceof APIError) return (reason.code && refusals[reason.code]) || reason.message;
  return "The messenger couldn't be changed. Try again.";
}
