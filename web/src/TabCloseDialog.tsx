import { useState } from "react";
import { Dialog } from "./ui/Dialog";
import { formatCount } from "./ui/formatNumber";
import { resourceError } from "./features/auth/authOutcome";
import { useAccess } from "./features/auth/useProtectedRead";
import { DeletionEntries, DeletionRepository } from "./features/sandbox/DeletionEntries";
import { sandboxDeletionNotice } from "./features/sandbox/deletionNotice";
import { CloseAnswer, type CloseCheck, type Session, type TabCloseOperation } from "./api";

const answerLabels: Record<CloseAnswer, string> = {
  [CloseAnswer.Delete]: "Delete",
  [CloseAnswer.Keep]: "Keep",
  [CloseAnswer.DeleteAndRemember]: "Delete and remember",
};

interface Props {
  sandbox?: Session;
  operation: TabCloseOperation;
  onAnswer: (answer: CloseAnswer) => Promise<void>;
  onDismiss: () => void;
}

export function TabCloseDialog({ sandbox, operation, onAnswer, onDismiss }: Props) {
  const accessReady = useAccess().phase === "ready";
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const name = sandbox?.display_identity?.name;
  const repository = sandbox?.repository_path;
  const answer = async (value: CloseAnswer) => {
    setBusy(true);
    setError("");
    try { await onAnswer(value); }
    catch (reason) { setError(resourceError(reason)); }
    finally { setBusy(false); }
  };
  return <Dialog appearance="legacy" className="deletion-dialog" size="48rem" trapFocus={accessReady} title={name ? `Delete sandbox ${name} with its last tab?` : operation.question ?? "Close sandbox"} onCancel={onDismiss} busy={busy}>
    {operation.inspection_unavailable && <p>Unsaved work could not be inspected.</p>}
    {operation.close_check ? <CloseReport report={operation.close_check} repository={repository} /> : <DeletionRepository path={repository} />}
    <p>{sandboxDeletionNotice}</p>
    {error && <p role="alert">{error}</p>}
    <div className="dialog-actions">{operation.answers?.map(value =>
      <button key={value} disabled={busy} className={value === CloseAnswer.Keep ? "secondary" : "danger"}
        onClick={() => void answer(value)}>{answerLabels[value]}</button>,
    )}</div>
  </Dialog>;
}

function CloseReport({ report, repository }: { report: CloseCheck; repository?: string }) {
  const files = [...report.modified_files, ...report.untracked_files, ...(report.ignored_files ?? [])];
  // Local commits and stashes first: many files must not push them past the first 10.
  const entries = [
    ...report.local_commits.map((commit, index) => ({ key: `commit-${index}`, content: <>Local commit: {commit}</> })),
    ...report.stashes.map((stash, index) => ({ key: `stash-${index}`, content: <>Stash: {stash}</> })),
    ...files.map((file, index) => ({ key: `file-${index}`, content: <code>{file}</code> })),
  ];
  return <>
    <DeletionEntries repository={repository} count={`Unsaved work: ${formatCount(entries.length, "entry", "entries")}`} entries={entries} />
    <p>{report.active_executions} active executions will stop.</p>
  </>;
}
