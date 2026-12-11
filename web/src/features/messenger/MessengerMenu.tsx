import { useEffect, useRef, useState } from "react";
import { api, type MessengerMode } from "../../api";
import { APIError } from "../../httpError";
import { OptionsMenuRadio } from "../../ui/OptionsPopover";
import type { ConversationSnapshot } from "../conversationHistory/types";
import { messengerMode, messengerOptions, messengerRefusal, projectNeedsRepository } from "./messenger";

// V1 asks for a moment while it rules out the agent's background work.
const backgroundChecks = 5;

/** The messenger of a running sandbox, changed live from the session title menu. */
export function MessengerMenu({ snapshot, repository }: { snapshot: ConversationSnapshot; repository?: string }) {
  const stored = messengerMode(snapshot);
  // A confirmed change is shown until the snapshot that follows it arrives.
  const [confirmed, setConfirmed] = useState<{ mode: MessengerMode; seq: number }>();
  const [pending, setPending] = useState<MessengerMode>();
  const [error, setError] = useState("");
  const mounted = useRef(true);
  useEffect(() => () => { mounted.current = false; }, []);
  const current = confirmed?.seq === snapshot.state_seq ? confirmed.mode : stored;
  const unsupported = snapshot.messenger === "unsupported";

  const change = async (mode: MessengerMode) => {
    setError("");
    setPending(mode);
    const seq = snapshot.state_seq;
    try {
      for (let attempt = 1; ; attempt++) {
        try {
          const result = await api.changeMessenger(snapshot.id, mode, current);
          if (mounted.current) setConfirmed({ mode: result.mode, seq });
          return;
        } catch (reason) {
          if (!(reason instanceof APIError) || reason.code !== "checking_background_work" || attempt >= backgroundChecks) throw reason;
          await new Promise(resolve => setTimeout(resolve, reason.retryAfterMs || 1000));
          if (!mounted.current) return;
        }
      }
    } catch (reason) {
      if (mounted.current) setError(messengerRefusal(reason));
    } finally {
      if (mounted.current) setPending(undefined);
    }
  };

  return <div role="group" aria-label="Messenger" className="ui-options-section" aria-busy={pending !== undefined || undefined}>
    <div className="ui-options-section-heading" aria-hidden="true">Messenger</div>
    <div className="ui-options-radio-row">
      {messengerOptions.map(({ value, label }) => <OptionsMenuRadio key={value} label={label} checked={current === value}
        disabled={unsupported || value === "project" && !repository} busy={pending !== undefined} onSelect={() => void change(value)} />)}
    </div>
    {unsupported && <p role="status">This sandbox doesn't support the messenger.</p>}
    {!unsupported && !repository && <p role="status">{projectNeedsRepository}</p>}
    {pending !== undefined && <p role="status">Switching the messenger…</p>}
    {error && <p role="alert">{error}</p>}
  </div>;
}
