import { useState } from "react";
import { Dialog } from "./ui/Dialog";
import { resourceError } from "./features/auth/authOutcome";
import { useAccess } from "./features/auth/useProtectedRead";
import { sandboxDeletionNotice } from "./features/sandbox/deletionNotice";
import { CloseAnswer, type CloseCheck, type TabCloseOperation } from "./api";

const answerLabels: Record<CloseAnswer, string> = {
  [CloseAnswer.Delete]: "Delete",
  [CloseAnswer.Keep]: "Keep",
  [CloseAnswer.DeleteAndRemember]: "Delete and remember",
};

interface Props {
  operation: TabCloseOperation;
  onAnswer: (answer: CloseAnswer) => Promise<void>;
  onDismiss: () => void;
}

export function TabCloseDialog({ operation, onAnswer, onDismiss }: Props) {
  const accessReady = useAccess().phase === "ready";
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const answer = async (value: CloseAnswer) => {
    setBusy(true);
    setError("");
    try { await onAnswer(value); }
    catch (reason) { setError(resourceError(reason)); }
    finally { setBusy(false); }
  };
  return <Dialog appearance="legacy" trapFocus={accessReady} title={operation.question ?? "Close sandbox"} onCancel={onDismiss} busy={busy}>
    {operation.inspection_unavailable && <p>Unsaved work could not be inspected.</p>}
    {operation.close_check && <CloseReport report={operation.close_check} />}
    <p>{sandboxDeletionNotice}</p>
    {error && <p role="alert">{error}</p>}
    <div className="dialog-actions">{operation.answers?.map(value =>
      <button key={value} disabled={busy} className={value === CloseAnswer.Keep ? "secondary" : "danger"}
        onClick={() => void answer(value)}>{answerLabels[value]}</button>,
    )}</div>
  </Dialog>;
}

function CloseReport({ report }: { report: CloseCheck }) {
  const files = [...report.modified_files, ...report.untracked_files, ...(report.ignored_files ?? [])];
  return <>
    {files.map((file, index) => <p key={`file-${index}`}><code>{file}</code></p>)}
    {report.local_commits.map((commit, index) => <p key={`commit-${index}`}>Local commit: {commit}</p>)}
    {report.stashes.map((stash, index) => <p key={`stash-${index}`}>Stash: {stash}</p>)}
    <p>{report.active_executions} active executions will stop.</p>
  </>;
}
