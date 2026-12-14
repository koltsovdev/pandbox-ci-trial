import type { IntegrationStatus } from './api';
import { effectiveConnectionState } from './connectionFreshness';

export const AGENTS = {
  codex: { label: 'Codex', launcher: '/opt/pandbox/runtime/bin/pandbox-codex-launch', symbol: '✦', connection: 'codex_connection', observationLease: true, titleWithoutRepository: false, fullAccess: 'Codex can run commands without approval and without its own workspace sandbox.' },
  claude: { label: 'Claude Code', launcher: '/opt/pandbox/runtime/bin/pandbox-claude-launch', symbol: '✳', connection: 'claude_connection', observationLease: false, titleWithoutRepository: true, fullAccess: 'Claude Code can run commands and edit files without approval.' },
} as const;
export type AgentKind = keyof typeof AGENTS;
export type LaunchKind = AgentKind | 'terminal';
export const AGENT_KINDS = Object.keys(AGENTS) as AgentKind[];
export const LAUNCH_KINDS: LaunchKind[] = [...AGENT_KINDS, 'terminal'];
export function isAgentKind(kind: unknown): kind is AgentKind { return typeof kind === 'string' && Object.hasOwn(AGENTS, kind); }
export function isAgentTab(tab: { launch_kind?: string }): tab is typeof tab & {launch_kind: AgentKind} { return isAgentKind(tab.launch_kind); }
export function launchLabel(kind: string) { return isAgentKind(kind) ? AGENTS[kind].label : 'Terminal'; }
export function canLaunchAgent(status: IntegrationStatus, kind: AgentKind, now = performance.now()): boolean {
  const connection = status[AGENTS[kind].connection];
  if (!connection?.can_launch) return false;
  if (AGENTS[kind].observationLease)
    return effectiveConnectionState(connection, now) === 'connected';
  return true;
}

export function agentBadgeURL(kind: AgentKind): string {
  return `${import.meta.env.BASE_URL}agent-icons/${kind}.png`;
}
