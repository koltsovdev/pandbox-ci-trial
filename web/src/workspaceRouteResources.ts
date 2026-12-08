import type { Session, TerminalResource } from "./api";
import type { WorkspaceRoute } from "./workspaceNavigation";

export function canViewWorkspaceTab(session: Session) {
  return session.launch_mode !== "headless" && !session.incompatibility &&
    session.status !== "deleted" && session.status !== "deleting" && session.status !== "failed" &&
    !session.deletion_phase && session.ready_for_work !== false;
}

export function isWorkspaceTab(tab: TerminalResource, sandboxId: string) {
  return tab.session_id === sandboxId && (!tab.purpose || tab.purpose === "workspace");
}

export function firstWorkspaceRoute(sandboxes: Session[], tabs: Record<string, TerminalResource[]>, closed: ReadonlySet<string>): WorkspaceRoute {
  const sandbox = sandboxes.find((item) => item.status !== "deleted" && item.status !== "deleting" && !item.deletion_phase) ??
    sandboxes.find((item) => item.status !== "deleted");
  return sandbox ? firstSandboxRoute(sandbox, tabs[sandbox.id] ?? [], closed) : { kind: "workspace" };
}

export function firstSandboxRoute(sandbox: Session, tabs: TerminalResource[], closed: ReadonlySet<string>): WorkspaceRoute {
  const first = canViewWorkspaceTab(sandbox) && tabs.find((tab) =>
    isWorkspaceTab(tab, sandbox.id) && !tab.closed_at && !closed.has(tab.id) && tab.state !== "ended");
  return first ? { kind: "terminal", sandboxId: sandbox.id, terminalId: first.id } : { kind: "sandbox", sandboxId: sandbox.id };
}
