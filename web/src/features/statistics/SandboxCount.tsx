import { useState, type FormEvent } from "react";
import { APIError, api, type SandboxCount as Count } from "../../api";
import { Button } from "../../ui/Button";
import { NumberField } from "../../ui/NumberField";
import { isAuthInterruption, resourceError } from "../auth/authOutcome";
import { useLiveReading } from "./useLiveReading";

function roomNote({ used, maximum, ceiling }: Count) {
  if (used < maximum) return;
  if (used > maximum) return `Nothing is deleted. You can create sandboxes again when fewer than ${maximum} are left.`;
  return maximum < ceiling
    ? "No room for new sandboxes. Delete one or raise the maximum."
    : "No room for new sandboxes. Delete one to create another.";
}

/** How many sandboxes exist, and the maximum the owner can change. */
export function SandboxCount() {
  const { value: read, stale } = useLiveReading(api.sandboxCount);
  const [saved, setSaved] = useState<Count>();
  const [draft, setDraft] = useState<{ value: string; revision: number }>();
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);
  // A read that started before a save can finish after it.
  const count = saved && (!read || saved.revision > read.revision) ? saved : read;
  if (!count) return stale ? <p role="status" className="pool-waiting">The number of sandboxes is unavailable. Retrying automatically.</p> : null;

  const { used, maximum, ceiling } = count;
  const value = draft?.value ?? String(maximum);
  const next = Number(value);
  const changed = value !== String(maximum);
  const valid = Number.isInteger(next) && next >= 1 && next <= ceiling;
  if (draft && !changed && !busy) {
    // Nothing is left to save; a read can also confirm a save whose reply was lost.
    setDraft(undefined);
    setError("");
  }
  const problem = changed && !valid ? `Enter a whole number from 1 to ${ceiling}.` : error;
  const note = roomNote(count);

  const save = async (event: FormEvent) => {
    event.preventDefault();
    if (!draft || !changed || !valid || busy) return;
    setBusy(true);
    setError("");
    try {
      setSaved(await api.saveSandboxMaximum(draft.revision, next));
      setDraft(undefined);
    } catch (reason) {
      if (reason instanceof APIError && reason.code === "revision_conflict") {
        setSaved(await api.sandboxCount().catch(() => undefined));
        setDraft(undefined);
        setError(resourceError(reason));
      } else if (!isAuthInterruption(reason)) {
        setError("Could not confirm the change. Try again.");
      }
    } finally {
      setBusy(false);
    }
  };

  return <form className="sandbox-count" noValidate onSubmit={event => void save(event)}>
    <div className="pool-reading">
      <div><strong>Sandboxes</strong><span className="sandbox-count-value">{used} of
        <NumberField aria-label="Maximum number of sandboxes" aria-invalid={(changed && !valid) || undefined}
          min={1} max={ceiling} step={1} inputMode="numeric" value={value} disabled={busy}
          onChange={event => {
            setDraft({ value: event.target.value, revision: draft?.revision ?? count.revision });
            setError("");
          }} />
        {changed && <Button appearance="compact" variant="secondary" type="submit" disabled={!valid || busy}>{busy ? "Saving…" : "Save"}</Button>}
      </span></div>
      <div className="pool-bar">
        <meter aria-label="Sandboxes" min={0} max={maximum} value={Math.min(used, maximum)} />
        <span className="pool-percent">{Math.round(used / maximum * 100)}%</span>
      </div>
    </div>
    <p>Every sandbox counts until it is deleted, including stopped ones. The more run at once, the less CPU and memory each one gets.</p>
    {problem ? <p className="sandbox-count-error" role="alert">{problem}</p> : note && <p className="pool-waiting" role="status">{note}</p>}
  </form>;
}
