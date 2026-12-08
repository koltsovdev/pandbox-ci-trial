import type { Session } from "./api";

export function DeletionStatus({ sandbox }: { sandbox: Session }) {
  if (!sandbox.deletion_phase) return null;
  return <section role={sandbox.deletion_error ? "alert" : "status"}>
    <h2>{sandbox.deletion_error ? "Deletion blocked" : "Deleting sandbox"}</h2>
    <p>Waiting for confirmed cleanup of sandbox files and service data.</p>
    {sandbox.deletion_error && <p>Reason: {sandbox.deletion_error}</p>}
    {sandbox.operation_id && <p>Diagnostic reference: {sandbox.operation_id}</p>}
  </section>;
}
