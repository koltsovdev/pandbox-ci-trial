import { useRef, useState } from "react";
import { APIError, api, type Session, type TerminalResource } from "../../api";
import { isAuthInterruption, resourceError } from "../auth/authOutcome";

type RecapTarget =
  | { kind: "session"; resource: Session; onSaved: (value: Session) => void }
  | { kind: "terminal"; resource: TerminalResource; onSaved: (value: TerminalResource) => void };

export function useRecapSetting(target?: RecapTarget) {
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const request = useRef(false);
  const enabled = target?.resource.recap_enabled !== false;
  const change = async (next: boolean) => {
    if (!target || request.current) return;
    request.current = true;
    setBusy(true);
    setError("");
    const { id, recap_setting_revision = 0 } = target.resource;
    try {
      if (target.kind === "session") {
        const { session } = await api.updateSessionRecap(id, recap_setting_revision, next);
        target.onSaved(session);
      } else {
        const { terminal } = await api.updateTerminalRecap(id, recap_setting_revision, next);
        target.onSaved(terminal);
      }
    } catch (reason) {
      if (reason instanceof APIError && reason.code === "revision_conflict") {
        const confirmed = reason.body as { session?: Session; terminal?: TerminalResource } | undefined;
        if (target.kind === "session" && confirmed?.session?.id === id) target.onSaved(confirmed.session);
        if (target.kind === "terminal" && confirmed?.terminal?.id === id) target.onSaved(confirmed.terminal);
      }
      if (!isAuthInterruption(reason)) setError(resourceError(reason, "Could not save the summary setting."));
    } finally {
      request.current = false;
      setBusy(false);
    }
  };

  return { enabled, busy, error, change };
}
