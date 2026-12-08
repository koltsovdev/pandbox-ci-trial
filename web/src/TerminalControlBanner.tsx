import type { AttachmentControlState } from "./terminalControl";
import { terminalControlBanner } from "./terminalControl";

export function TerminalControlBanner({
  state,
  onTakeControl,
}: {
  state: AttachmentControlState;
  onTakeControl: () => void;
}) {
  const banner = terminalControlBanner(state);
  if (!banner) return null;
  return (
    <section
      className="terminal-control-banner"
      role="status"
      aria-live="polite"
    >
      <div>
        <strong>{banner.message}</strong>
        {state.takeover === "pending" && <small>Transferring control…</small>}
      </div>
      {banner.takeControl && (
        <button
          type="button"
          disabled={state.takeover === "pending"}
          onClick={onTakeControl}
        >
          {state.takeover === "pending" ? "Taking control…" : "Take control"}
        </button>
      )}
    </section>
  );
}
