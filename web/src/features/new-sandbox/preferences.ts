import { AGENT_KINDS, isAgentKind, type AgentKind, type LaunchKind } from "../../agents";
import type { AgentSelection, MessengerMode } from "../../api";
export type LaunchMode = LaunchKind
export type SandboxDraft = { repository: string; launch: LaunchMode; profile: { id: string; revision: number }; agentFullAccess: boolean }
// repositorySource is the selected repository's source, fixed at submission so
// every idempotent retry sends the same capability.
export type PendingCreation = { owner: string; key: string; initialOperation: string; initialTitle?: string; draft: SandboxDraft; headless?: AgentSelection; peer?: AgentSelection; classic?: AgentSelection; messenger?: MessengerMode; askQuestions?: boolean; repositorySource?: 'gitlab'|'github'; state: 'submitting'|'checking'|'accepted'|'ready'|'failed'; sessionId?: string; displayedTerminalId?: string; error?: string; /** The maximum that refused this creation. */ sandboxLimit?: number; requestDispatched?: boolean; cancelRequested?: boolean }

const revision = 3
const prefix = () => `pandbox.new-sandbox.${location.origin}`
const key = (owner: string, kind: string) => `${prefix()}.${owner}.${kind}`

export function loadDraft(owner: string): SandboxDraft | null { const value = parse(key(owner, 'draft'), validDraft); return value && normalizeDraft(value) }
export function saveDraft(owner: string, value: SandboxDraft) { safeSet(key(owner, 'draft'), { revision, value }) }
export function saveAccepted(owner: string, value: SandboxDraft) {
  saveDraft(owner, value)

}

export function loadPending(owner: string): PendingCreation | null {
  const value = parse(key(owner, 'pending'), validPending);
  if (!value) return null;
  if (value.headless !== undefined && value.classic !== undefined) return null;
  const agent = value.headless !== undefined ? value.headless : value.classic;
  if (agent !== undefined && (!validAgent(agent) || agent.kind !== value.draft.launch)) return null;
  // A pair's peer may be another agent than the draft's. Dropping only the
  // peer would retry the same key with a different request.
  if (value.peer !== undefined && (!value.headless || !validAgent(value.peer))) return null;
  return {...value, draft: normalizeDraft(value.draft)};
}
export function savePending(owner: string, value: PendingCreation | null) { if (value) safeSet(key(owner, 'pending'), { revision, value }); else safeRemove(key(owner, 'pending')) }
export function warningAcknowledged(owner: string, warningRevision: number, provider: AgentKind = AGENT_KINDS[0]) { return safeGet(key(owner, `full-access-${provider}-${warningRevision}`)) === 'true' }
export function acknowledgeWarning(owner: string, warningRevision: number, provider: AgentKind = AGENT_KINDS[0]) { try { localStorage.setItem(key(owner, `full-access-${provider}-${warningRevision}`), 'true') } catch { /* optional browser preference */ } }

function parse<T>(storageKey: string, validate: (value: unknown) => value is T): T | null { try { const parsed = JSON.parse(safeGet(storageKey) || 'null'); return parsed?.revision === revision && validate(parsed.value) ? parsed.value : null } catch { return null } }
function validAgent(value: unknown): value is AgentSelection { const agent = value as AgentSelection; return Boolean(agent) && isAgentKind(agent.kind) && typeof agent.model === 'string' && agent.model.length > 0 && typeof agent.effort === 'string' && agent.effort.length > 0 }
function validDraft(value: unknown): value is SandboxDraft { const draft = value as SandboxDraft; return Boolean(draft) && typeof draft.repository === 'string' && (isAgentKind(draft.launch) || draft.launch === 'terminal') && Boolean(draft.profile) && typeof draft.profile.id === 'string' && draft.profile.id.length > 0 && Number.isSafeInteger(draft.profile.revision) && draft.profile.revision > 0 && typeof draft.agentFullAccess === 'boolean' && !('tools' in draft) }
function validPending(value: unknown): value is PendingCreation { const pending = value as PendingCreation; return Boolean(pending) && typeof pending.owner === 'string' && typeof pending.key === 'string' && typeof pending.initialOperation === 'string' && (pending.initialTitle === undefined || typeof pending.initialTitle === 'string') && (pending.repositorySource === undefined || pending.repositorySource === 'gitlab' || pending.repositorySource === 'github') && (pending.askQuestions === undefined || typeof pending.askQuestions === 'boolean') && (pending.messenger === undefined || ['off', 'project', 'all'].includes(pending.messenger)) && ['submitting', 'checking', 'accepted', 'ready', 'failed'].includes(pending.state) && (pending.sessionId === undefined || typeof pending.sessionId === 'string') && (pending.displayedTerminalId === undefined || typeof pending.displayedTerminalId === 'string') && (pending.error === undefined || typeof pending.error === 'string') && (pending.cancelRequested === undefined || typeof pending.cancelRequested === 'boolean') && (pending.requestDispatched === undefined || typeof pending.requestDispatched === 'boolean') && validDraft(pending.draft) }
function safeGet(storageKey: string) { try { return localStorage.getItem(storageKey) } catch { return null } }
function safeSet(storageKey: string, value: unknown) { try { localStorage.setItem(storageKey, JSON.stringify(value)) } catch { /* creation still works without storage */ } }
function safeRemove(storageKey: string) { try { localStorage.removeItem(storageKey) } catch { /* best effort */ } }

function normalizeDraft(draft: SandboxDraft): SandboxDraft { return {repository: draft.repository, launch: draft.launch, profile: {id: draft.profile.id, revision: draft.profile.revision}, agentFullAccess: draft.agentFullAccess} }
