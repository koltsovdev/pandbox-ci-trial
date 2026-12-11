import type { AgentKind } from "../../agents";
import type { EnvironmentResolution, Session } from "../../api";
import type { ConversationSnapshot } from "../conversationHistory/types";
import { messengerMode, messengerOptions } from "../messenger/messenger";
import { metadata, profileComponentName } from "../new-sandbox/components";
import { attributedText, bytesToGiB, gib, vcpu, type PlotPoint } from "../statistics/series";
import type { Statistics } from "../statistics/types";

export type Tone = "success" | "accent" | "muted" | "danger";

// Provision steps as the record reports them, in words.
const phases: Record<string, string> = {
  resolve_spec: "Resolving the environment",
  ensure_download_cache: "Preparing downloads",
  ensure_workspace: "Preparing the workspace",
  workspace_recorded: "Preparing the workspace",
  materialize_workspace: "Preparing the workspace",
  ensure_service_network: "Starting services",
  ensure_service_image: "Starting services",
  ensure_service_volume: "Starting services",
  ensure_service_container: "Starting services",
  observe_service: "Starting services",
  initial_start: "Starting the sandbox",
  verify_runtime: "Starting the sandbox",
  prepare_repository: "Cloning the repository",
  verify_preparation: "Checking the environment",
  complete: "Almost ready",
  observe_ready: "Almost ready",
};

/** Ready, Preparing, Stopped or Failed, with a reason when there is one. */
export function sandboxStatus(session: Session): { label: string; tone: Tone; reason?: string } {
  if (session.incompatibility) return { label: "Unavailable after update", tone: "danger" };
  if (session.status === "failed") return { label: "Failed", tone: "danger", reason: session.failure?.trim() || undefined };
  if (session.status === "deleting" || session.status === "deleted")
    return { label: session.status === "deleted" ? "Deleted" : "Closing", tone: "muted" };
  if (["provisioning", "preparing", "starting"].includes(session.status))
    return { label: "Preparing", tone: "accent", reason: session.provisioning_phase ? phases[session.provisioning_phase] : undefined };
  // ready_for_work is also false whenever the runtime is unreachable.
  if (session.runtime_reachable === false) return { label: "Stopped", tone: "muted", reason: "The sandbox isn't running." };
  if (session.ready_for_work === false) return { label: "Preparing", tone: "accent", reason: "Preparing the project" };
  return { label: "Ready", tone: "success" };
}

export function relativeTime(at: string, now: number) {
  const minutes = Math.floor((now - Date.parse(at)) / 60_000);
  if (!Number.isFinite(minutes)) return "—";
  if (minutes < 1) return "just now";
  if (minutes < 60) return `${minutes} min ago`;
  const hours = Math.floor(minutes / 60);
  if (hours < 24) return `${hours} h ago`;
  const days = Math.floor(hours / 24);
  return days === 1 ? "yesterday" : `${days} days ago`;
}

export function uptime(seconds: number) {
  const days = Math.floor(seconds / 86_400), hours = Math.floor(seconds % 86_400 / 3600), minutes = Math.floor(seconds % 3600 / 60);
  return days ? `${days} d ${hours} h` : hours ? `${hours} h ${minutes} min` : `${minutes} min`;
}

type Kind = "tools" | "services" | "browser";
export type Component = { key: string; kind: Kind; name: string; version: string };

/** The components of a resolved environment, named as the profile editor names them. */
export function environmentComponents(environment: Pick<EnvironmentResolution, "tools" | "services" | "browser">): Component[] {
  const item = (kind: Kind, id: string, version: string) => ({ key: `${kind}:${id}`, kind, name: profileComponentName(metadata(id, kind)), version });
  return [
    ...environment.tools.map(tool => item("tools", tool.id, tool.version)),
    ...environment.services.map(service => item("services", service.id, service.version)),
    ...(environment.browser ? [item("browser", environment.browser.id, environment.browser.version)] : []),
  ];
}

export type Change = { kind: "added" | "changed" | "removed"; text: string };

/** What new sandboxes would get that this one was not built with. */
export function environmentDifference(recorded: Pick<EnvironmentResolution, "tools" | "services" | "browser">,
  ready: Pick<EnvironmentResolution, "tools" | "services" | "browser">): Change[] {
  const before = new Map(environmentComponents(recorded).map(item => [item.key, item]));
  const after = environmentComponents(ready);
  const changes: Change[] = [];
  for (const item of after) {
    const old = before.get(item.key);
    if (!old) changes.push({ kind: "added", text: `+ ${item.name} ${item.version}` });
    else if (old.version !== item.version) changes.push({ kind: "changed", text: `${item.name} ${old.version} → ${item.version}` });
  }
  const kept = new Set(after.map(item => item.key));
  for (const item of before.values()) if (!kept.has(item.key)) changes.push({ kind: "removed", text: `− ${item.name} ${item.version}` });
  return changes;
}

/** The smallest round ceiling (1–6, 8 or 10 × 10ⁿ) that leaves headroom above
    the peak; its half, the chart's middle line, stays a short number too. */
export function axisCeiling(peak: number) {
  if (!(peak > 0)) return undefined;
  const target = peak * 1.15, power = 10 ** Math.floor(Math.log10(target));
  return [1, 2, 3, 4, 5, 6, 8, 10].map(step => Number((step * power).toPrecision(6))).find(value => value >= target);
}

export type Trace = { points: PlotPoint[]; step: number; capacity?: number };

/**
 * This sandbox's history in the units its readings use: vCPU for CPU, as the
 * Statistics page's sandbox table and readout show it, and GiB for memory and
 * disk. A collector generation change breaks the line, as on that page.
 */
export function sandboxSeries(history?: Statistics): Record<"cpu" | "ram" | "disk", Trace> {
  const cpu: PlotPoint[] = [], ram: PlotPoint[] = [], disk: PlotPoint[] = [];
  let previous: Statistics["compute"]["points"][number] | undefined, breakBefore = false;
  for (const point of history?.compute.points ?? []) {
    breakBefore ||= previous?.manager_generation !== undefined && point.manager_generation !== undefined &&
      previous.manager_generation !== point.manager_generation &&
      (!previous.collector_shutdown || point.manager_generation !== previous.manager_generation + 1);
    previous = point;
    if (point.sandbox_unusable || point.sandbox_vcpu == null || point.sandbox_memory_bytes == null) continue;
    const time = Date.parse(point.captured_at);
    cpu.push({ time, breakBefore, value: point.sandbox_vcpu, reading: vcpu(point.sandbox_vcpu) });
    ram.push({ time, breakBefore, value: bytesToGiB(point.sandbox_memory_bytes), reading: gib(point.sandbox_memory_bytes) });
    breakBefore = false;
  }
  for (const point of history?.sandbox_disk.points ?? [])
    disk.push({ time: Date.parse(point.captured_at), value: point.sandbox?.bytes === undefined ? null : bytesToGiB(point.sandbox.bytes), reading: attributedText(point.sandbox) });
  const peak = (points: PlotPoint[]) => Math.max(0, ...points.map(point => point.value ?? 0));
  const computeStep = (history?.compute.step_seconds ?? 0) * 1000, diskStep = (history?.sandbox_disk.step_seconds ?? 0) * 1000;
  return {
    cpu: { points: cpu, step: computeStep, capacity: axisCeiling(peak(cpu)) },
    ram: { points: ram, step: computeStep, capacity: axisCeiling(peak(ram)) },
    disk: { points: disk, step: diskStep, capacity: axisCeiling(peak(disk)) },
  };
}

export type MessengerFields = Pick<ConversationSnapshot, "messenger" | "messenger_scope">;

/** The messenger's position as the session menu names it, or that the sandbox has none. */
export function messengerLabel(fields: MessengerFields) {
  if (fields.messenger === "unsupported") return "Not supported";
  const mode = messengerMode(fields);
  return messengerOptions.find(option => option.value === mode)?.label ?? "Off";
}

export type SandboxAgent = { role?: "primary" | "peer"; kind: AgentKind; model: string; effort: string };
export type AgentLine = { label: "Agent" | "Primary" | "Peer"; agent?: SandboxAgent };

/** The Agents heading and one line per agent. A pair whose participants are not
    known here (no conversation snapshot yet, or none in this view) stays a pair:
    the primary comes from the session's selection and the peer has no agent. */
export function agentLineup(session: Pick<Session, "session_mode" | "agent_selection">, agents?: SandboxAgent[]): { heading: string; lines: AgentLine[] } {
  const known = agents?.length ? agents : session.agent_selection ? [{ role: "primary" as const, ...session.agent_selection }] : [];
  if (session.session_mode !== "pair" && known.length < 2)
    return { heading: known.length ? "Single agent" : "Agent", lines: [{ label: "Agent", agent: known[0] }] };
  return { heading: "Agent pair", lines: [{ label: "Primary", agent: known.find(agent => agent.role !== "peer") },
    { label: "Peer", agent: known.find(agent => agent.role === "peer") }] };
}
