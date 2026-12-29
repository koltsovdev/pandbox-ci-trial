import { AGENTS, isAgentKind, launchLabel, type LaunchKind } from "../../agents";
import { api, type AgentSelection, type Session, type TerminalLaunch } from "../../api";
import { APIError } from "../../httpError";
import type { PendingCreation } from "./preferences";

type CreationReceipt = { sessionId: string; session?: Session };

export async function resolveCreationRepository(pending: PendingCreation) {
  if (pending.headless || !pending.draft.repository || pending.repositorySource) return pending.repositorySource;
  return (await api.repository(pending.draft.repository)).repository.source;
}

export async function requestCreation(pending: PendingCreation, signal: AbortSignal): Promise<CreationReceipt> {
  const { draft, headless, peer, classic, key, repositorySource } = pending;
  if (headless) {
    const result = await api.createConversation(draft.repository, draft.profile, headless, draft.agentFullAccess, key, signal, pending.messenger, peer, pending.askQuestions);
    const conversation = result?.conversation;
    if (!conversation?.session_id || !conversation.id) throw new Error("Conversation creation was not confirmed");
    return { sessionId: conversation.session_id };
  }
  const launch = terminalPreset(draft.launch, pending.initialTitle ?? launchLabel(draft.launch), classic);
  const capabilities = [
    ...(draft.repository && repositorySource ? [repositorySource] : []),
    ...(isAgentKind(draft.launch) ? [draft.launch] : []),
  ];
  const { session } = await api.createSession(draft.repository || undefined, capabilities, draft.profile,
    { ...launch, operation_id: pending.initialOperation }, key, signal, draft.agentFullAccess, ...(classic ? [classic] as const : []));
  return { sessionId: session.id, session };
}

export function observedCreation(pending: PendingCreation, reason: unknown): CreationReceipt | undefined {
  const session = !pending.headless && reason instanceof APIError ? reason.body.session as Session | undefined : undefined;
  if (session?.id) return { sessionId: session.id, session };
}

/** The owner cannot raise the maximum above this. Repeats session.MaxSandboxLimit of the server. */
export const HIGHEST_SANDBOX_LIMIT = 100;

/** The maximum number of sandboxes, when it refused the creation. */
export function refusedSandboxLimit(reason: APIError): number | undefined {
  if (reason.code !== "sandbox_limit_reached") return;
  return (reason.body.error as { limit?: number }).limit;
}

export function acceptCreation(pending: PendingCreation, sessionId: string): PendingCreation {
  return { ...pending, state: "accepted", sessionId };
}

export function advanceAcceptedCreation(pending: PendingCreation,
  navigate: (key: string, sandbox: string) => boolean, retire: (key: string) => void, visibleInInventory = false) {
  if (!pending.sessionId) return;
  const navigated = navigate(pending.key, pending.sessionId);
  if (pending.headless && !pending.cancelRequested && (navigated || visibleInInventory)) retire(pending.key);
}

export function terminalPreset(preset: LaunchKind, title: string, selection?: AgentSelection): TerminalLaunch {
  return isAgentKind(preset)
    ? {
        title,
        launch_kind: preset,
        argv: selection?.kind === preset ? [
          "/bin/bash", "-ic", `${AGENTS[preset].launcher} "$@" || exit "$?"; exec /bin/bash -i`,
          AGENTS[preset].launcher, "--model", selection.model,
          ...(preset === "codex" ? ["-c", `model_reasoning_effort=${JSON.stringify(selection.effort)}`] : ["--effort", selection.effort]),
        ] : [
          "/bin/bash",
          "-ic",
          `${AGENTS[preset].launcher}; exec /bin/bash -i`,
        ],
        working_dir: "/workspace/repo",
        environment: [],
        columns: 120,
        rows: 32,
      }
    : {
        title,
        launch_kind: "terminal",
        argv: ["/bin/bash", "--noprofile", "--norc", "-i"],
        working_dir: "/workspace/repo",
        environment: [],
        columns: 120,
        rows: 32,
      };
}
