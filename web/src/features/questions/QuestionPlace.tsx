import type { MergeQuestion } from "../../api";
import { SandboxBadge } from "../../SandboxBadge";
import { useDateTime } from "../../ui/DateTime";
import { Tooltip } from "../../ui/Tooltip";

export function Age({ since, now }: { since: string; now: number }) {
  const { formatDateTime } = useDateTime();
  const minutes = Math.max(0, Math.floor((now - Date.parse(since)) / 60_000));
  const label = minutes < 1 ? "now" : minutes < 60 ? `${minutes} min` : minutes < 48 * 60 ? `${Math.floor(minutes / 60)} h` : `${Math.floor(minutes / 1440)} d`;
  return <Tooltip label={formatDateTime(since)}><span className="question-age">{label}</span></Tooltip>;
}

export function Badge({ question }: { question: Pick<MergeQuestion, "sandbox"> }) {
  return <SandboxBadge sandbox={{ display_identity: question.sandbox }} />;
}
