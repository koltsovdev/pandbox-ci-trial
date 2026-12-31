import type { Session } from "../../api";

export const sandboxDeletionNotice =
  "Service data is deleted permanently. Files in /workspace and /home/sandbox stay on the host for up to 24 hours (less when disk space is low), recoverable only by the host administrator.";

export function deletionQuestion(sandbox?: Session) {
  const name = sandbox?.display_identity?.name;
  return name ? `Delete sandbox ${name}?` : "Delete sandbox?";
}
