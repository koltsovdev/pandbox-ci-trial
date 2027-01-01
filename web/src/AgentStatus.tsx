import type { ComponentPropsWithRef } from "react";
import { isAgentTab, launchLabel } from "./agents";
import type { TerminalResource } from "./api";
import { Tooltip } from "./ui/Tooltip";
import { TerminalIcon } from "./WorkspaceIcons";

export type TabPresentation = {
  label: string;
  kind: "lifecycle" | "idle" | "working" | "background" | "needs-input" | "unknown" | "error";
  model: string;
  effort: string;
  hint?: string;
  stale?: boolean;
};

export function tabPresentation(
  tab: TerminalResource,
  now = Date.now(),
): TabPresentation {
  const view = lastTabPresentation(tab, now);
  return tab.transport_stale ? { ...view, stale: true } : view;
}

function lastTabPresentation(tab: TerminalResource, now: number): TabPresentation {
  if (tab.state === "starting")
    return { label: "Starting…", kind: "lifecycle", model: "", effort: "" };
  if (tab.state === "stopping") {
    const unconfirmed =
      tab.cleanup_status === "unconfirmed" ||
      tab.end_reason === "termination_unconfirmed" ||
      Boolean(
        tab.stop_requested_at &&
          now - Date.parse(tab.stop_requested_at) >= 10_000,
      );
    return {
      label: unconfirmed ? "Cleanup unconfirmed" : "Closing…",
      kind: unconfirmed ? "error" : "lifecycle",
      model: "",
      effort: "",
    };
  }
  if (tab.state === "ended")
    return {
      label: "Ended",
      kind: "lifecycle",
      model: tab.agent?.model ?? "",
      effort: tab.agent?.effort ?? "",
    };
  if (!isAgentTab(tab))
    return { label: "Open", kind: "idle", model: "", effort: "" };
  const agent = tab.agent;
  const model = agent?.model || "Model unavailable";
  const effort = agent?.effort || "Effort unavailable";
  if (!agent || agent.activity === "unknown")
    return {
      label: agent?.status_reason || "Status unavailable",
      kind: "unknown",
      model,
      effort,
    };
  if (agent.activity === "error")
    return {
      label:
        agent.status_reason ||
        `${launchLabel(tab.launch_kind)} error`,
      kind: "error",
      model,
      effort,
    };
  if (agent.activity === "needs_input")
    return { label: "Needs input", kind: "needs-input", model, effort };
  if (agent.activity === "working")
    return { label: "Working", kind: "working", model, effort };
  return { label: "Idle", kind: "idle", model, effort };
}

export function ActivityIndicator({
  tab,
  now,
}: {
  tab: TerminalResource;
  now?: number;
}) {
  const view = tabPresentation(tab, now);
  if (!isAgentTab(tab))
    return (
      <span
        className="activity-indicator terminal-status"
        role="img"
        aria-label={view.label}
      >
        <TerminalIcon />
      </span>
    );
  return <SessionActivityIndicator view={view} />;
}

/** The nine blocks: a snake for a turn or a tool, a belt for background work. Without a label the text beside them says it. A tooltip passes its ref and handlers. */
export function ActivityBlocks({ kind, label, ...props }: { kind: "working" | "background"; label?: string } & Omit<ComponentPropsWithRef<"span">, "className" | "children">) {
  return (
    <span
      {...props}
      className={`activity-indicator ${kind}`}
      role={label ? "img" : undefined}
      aria-label={label}
      aria-hidden={label ? undefined : true}
    >
      {Array.from({ length: 9 }, (_, index) => (
        <i key={index} />
      ))}
    </span>
  );
}

export function SessionActivityIndicator({
  view,
}: {
  view: Pick<TabPresentation, "label" | "kind" | "hint" | "stale">;
}) {
  const kind = view.stale ? "unknown" : view.kind;
  if (kind === "working" || kind === "background") {
    const indicator = <ActivityBlocks kind={kind} label={view.label} />;
    return view.hint ? <Tooltip label={view.hint} position="right">{indicator}</Tooltip> : indicator;
  }
  if (kind === "needs-input")
    return (
      <span
        className="activity-indicator needs-input"
        role="img"
        aria-label="Needs input"
      >
        !
      </span>
    );
  return (
    <span
      className={`activity-indicator ${kind}`}
      role="img"
      aria-label={view.label}
      title={view.hint}
    />
  );
}

export function AgentMetadataLine({
  tab,
  now,
}: {
  tab: TerminalResource;
  now?: number;
}) {
  const view = tabPresentation(tab, now);
  if (!isAgentTab(tab))
    return <small>{view.label}</small>;
  const effort = view.effort === "default" ? "Default" : view.effort;
  return (
    <small className="agent-metadata" title={`${view.model} · ${effort}`}>
      <span>{view.model}</span>
      <b aria-hidden="true"> · </b>
      <span>{effort}</span>
    </small>
  );
}
