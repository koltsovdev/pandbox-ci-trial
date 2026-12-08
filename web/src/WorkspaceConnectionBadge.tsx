import { useEffect, useRef, useState, type RefObject } from "react";
import type { WorkspaceConnectionState } from "./workspaceStream";

const RECONNECT_BADGE_DELAY_MS = 2_000;
const CONNECTED_BADGE_DURATION_MS = 3_000;
const labels = { reconnecting: "Reconnecting…", connected: "Connected" };
export type ConnectionBadgeState = keyof typeof labels | null;
type SetBadge = (badge: ConnectionBadgeState) => void;

function delayedBadge(milliseconds: number, update: () => void) {
  const timer = window.setTimeout(update, milliseconds);
  return () => window.clearTimeout(timer);
}

function reconnecting(setBadge: SetBadge, showedReconnect: RefObject<boolean>) {
  setBadge(null);
  return delayedBadge(RECONNECT_BADGE_DELAY_MS, () => {
    showedReconnect.current = true;
    setBadge("reconnecting");
  });
}

function recovered(setBadge: SetBadge, showedReconnect: RefObject<boolean>) {
  if (!showedReconnect.current) return;
  showedReconnect.current = false;
  setBadge("connected");
  return delayedBadge(CONNECTED_BADGE_DURATION_MS, () => setBadge(null));
}

export function useWorkspaceConnectionBadge(state: WorkspaceConnectionState): ConnectionBadgeState {
  const [badge, setBadge] = useState<ConnectionBadgeState>(null);
  const showedReconnect = useRef(false);
  // Reconnect attempts pass through several states without ending the outage.
  const phase = state === "live" || state === "auth_required" ? state : "disconnected";
  useEffect(() => {
    if (phase === "disconnected") return reconnecting(setBadge, showedReconnect);
    if (phase === "live") return recovered(setBadge, showedReconnect);
    showedReconnect.current = false;
    setBadge(null);
  }, [phase]);
  return badge;
}

export function WorkspaceConnectionBadge({ state }: { state: ConnectionBadgeState }) {
  if (!state) return null;
  return <span className={`workspace-connection-badge ${state}`} aria-hidden="true" title={labels[state]}>{state === "reconnecting" ? "!" : null}</span>;
}

export function WorkspaceConnectionStatus({ state }: { state: ConnectionBadgeState }) {
  // Keep this live region mounted outside menu buttons and inert navigation.
  return <span className="workspace-connection-announcement" role="status" aria-label="Workspace connection">{state ? labels[state] : ""}</span>;
}
