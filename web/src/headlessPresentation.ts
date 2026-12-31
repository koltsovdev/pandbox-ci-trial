import type { TabPresentation } from "./AgentStatus";
import type { ExecutionObservation, Session } from "./api";
import { formatDateTime } from "./ui/DateTime";

export const integrationUnverified = "Integration unverified";

export type RuntimeSource = {
  connected: boolean;
  health?: string;
  observedAt?: string;
  freshUntil?: number;
  disconnectedAt?: { wall: number; monotonic: number };
};
export function headlessPresentation(
  session: Session,
  source: RuntimeSource | undefined,
  now: number,
  timeZone: string | null,
) {
  const view = lastHeadlessPresentation(session, source, now, timeZone);
  return source && !source.connected ? { ...view, stale: true } : view;
}

function lastHeadlessPresentation(session: Session, source: RuntimeSource | undefined, now: number, timeZone: string | null) {
  if (session.incompatibility)
    return { state: "error", label: "Unavailable after update" };
  if (session.status === "deleting" || session.status === "deleted")
    return {
      state: "ended",
      label: session.status === "deleted" ? "Deleted" : "Closing",
    };
  if (session.status === "failed") return { state: "error", label: "Failed" };
  if (
    session.ready_for_work === false ||
    ["provisioning", "preparing", "starting"].includes(session.status)
  )
    return { state: "starting", label: "Preparing" };
  const observed = Date.parse(source?.observedAt ?? "");
  if (
    !source ||
    source.health !== "healthy" ||
    (source.freshUntil !== undefined
      ? (source.disconnectedAt?.monotonic ?? performance.now()) >= source.freshUntil
      : !Number.isFinite(observed) || (source.disconnectedAt?.wall ?? now) - observed > 15_000) ||
    !session.runtime_reachable ||
    session.conversation_activity?.working === null
  )
    return { state: "unknown", label: "Status unavailable" };
  const observation = session.execution_observation;
  if (observation?.observation_state === "termination_unconfirmed")
    return { state: "unknown", label: "Termination unconfirmed", hint: "Termination unconfirmed" };
  if (observation?.observation_state === "stopping")
    return { state: "working", label: "Stopping", hint: "Stopping" };
  const activity = session.conversation_activity;
  if (activity?.background)
    return { state: "background", label: "Background work", hint: "Background work" };
  if (activity?.uncertain)
    return { state: "working", label: "Working", hint: "Activity uncertain" };
  return (activity?.working ?? ((session.active_executions ?? 0) > 0))
    ? { state: "working", label: "Working", hint: observation ? activityLabel(observation, now, timeZone) : undefined }
    : { state: "idle", label: "Idle" };
}

const PENDING_ACTIVITY: Record<string, string> = {
  provider_tool_pending: "Running a command",
  provider_model_request_pending: "Waiting for the model",
  provider_outer_cell_pending: "Running code",
};

function elapsed(ms: number) {
  const seconds = Math.max(0, Math.floor(ms / 1000));
  if (seconds < 60) return `${seconds}s`;
  const minutes = Math.floor(seconds / 60);
  if (minutes < 60) return `${minutes}m ${seconds % 60}s`;
  return `${Math.floor(minutes / 60)}h ${minutes % 60}m`;
}

// The last confirmed activity and how long it has lasted. A pending boundary
// without its start comes from a runtime that predates pending_since.
function activityLabel(observation: ExecutionObservation, now: number, timeZone: string | null) {
  const activity = PENDING_ACTIVITY[observation.pending_boundary ?? ""];
  const since = Date.parse(observation.pending_since ?? "");
  if (activity && Number.isFinite(since)) return `${activity} · ${elapsed(now - since)}`;
  const last = Date.parse(observation.last_progress_at ?? "");
  const known = Number.isFinite(last);
  if (observation.observation_state === "no_recent_progress")
    return known
      ? `No agent events for ${Math.max(1, Math.floor((now - last) / 60_000))} min (last confirmed ${formatDateTime(last, timeZone, { style: "time", inlineOffset: true })})`
      : "No recent agent events (last confirmed event unavailable)";
  if (activity) return "Working · activity unknown";
  if (observation.observation_state === "progress_unavailable")
    return `Observation unavailable — last confirmed event ${known ? formatDateTime(last, timeZone, { style: "time" }) : "unavailable"}`;
  return known ? `Working · last event ${elapsed(now - last)} ago` : "Working · activity unknown";
}

export function apiSessionActivity(
  session: Session,
  source: RuntimeSource | undefined,
  now: number,
  timeZone: string | null,
): Pick<TabPresentation, "kind" | "label" | "hint" | "stale"> {
  const view = headlessPresentation(session, source, now, timeZone);
  const kind =
    view.state === "starting" || view.state === "ended"
      ? "lifecycle"
      : view.state;
  return { kind: kind as TabPresentation["kind"], label: view.label, hint: view.hint, stale: "stale" in view ? view.stale : false };
}
