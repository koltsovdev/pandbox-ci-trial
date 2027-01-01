import type { Session } from "./api";

// REST and Workspace use the same durable lifecycle revision, including stop
// and deletion commits. An earlier ready snapshot cannot reopen admission.
export function mergeSessionProjection(existing: Session | undefined, incoming: Session): Session {
  if (!existing || existing.id !== incoming.id) return incoming;
  if ((existing.status === "deleting" || existing.status === "deleted") && incoming.status !== "deleting" && incoming.status !== "deleted") return existing;
  if ((incoming.view_revision ?? 0) < (existing.view_revision ?? 0)) return existing;
  const revision = (item: Session) => Math.max(item.provisioning?.revision ?? 0, item.incompatibility?.revision ?? 0);
  if (revision(incoming) < revision(existing)) return existing;
  if (existing.incompatibility && !incoming.incompatibility && incoming.status !== "deleted") return existing;
  if (existing.provisioning && (!incoming.provisioning || incoming.provisioning.operation_id !== existing.provisioning.operation_id)) return existing;
  // Lifecycle REST responses omit the owner workspace's conversation metadata.
  if (!incoming.session_mode && !incoming.last_activity_at && (existing.session_mode || existing.last_activity_at)) {
    incoming = { ...incoming, session_mode: existing.session_mode, last_activity_at: existing.last_activity_at };
  }
  if (incoming.session_integration === undefined && existing.session_integration !== undefined) {
    incoming = { ...incoming, session_integration: existing.session_integration };
  }
  if (incoming.conversation_activity === undefined && existing.conversation_activity !== undefined) {
    incoming = {
      ...incoming, service_controlled: existing.service_controlled,
      asks_questions: existing.asks_questions, open_questions: existing.open_questions, unread: existing.unread, first_unread_seq: existing.first_unread_seq,
      conversation_activity: existing.conversation_activity, execution_observation: existing.execution_observation,
    };
  }
  if ((incoming.agent_selection_revision ?? 0) < (existing.agent_selection_revision ?? 0)) {
    return {
      ...incoming,
      agent_selection: existing.agent_selection,
      agent_selection_revision: existing.agent_selection_revision,
      display_title: incoming.title === existing.title ? existing.display_title : incoming.display_title,
    };
  }
  return incoming;
}

// Both PATCH variants return title and recap from the same durable revision.
// Apply them together before advancing the fence, retaining the Workspace projection.
export function mergeSessionMetadata(existing: Session, saved: Session): Session {
  if (existing.id !== saved.id ||
    (saved.recap_setting_revision ?? 0) < (existing.recap_setting_revision ?? 0)) return existing;
  const useSavedView = (saved.view_revision ?? 0) >= (existing.view_revision ?? 0);
  return {
    ...existing,
    view_revision: Math.max(existing.view_revision ?? 0, saved.view_revision ?? 0),
    recap_setting_revision: saved.recap_setting_revision,
    recap_enabled: saved.recap_enabled,
    title: useSavedView ? saved.title : existing.title,
    display_title: useSavedView ? saved.display_title : existing.display_title,
    recap: useSavedView ? saved.recap : existing.recap,
  };
}

// Current unavailability is not evidence that this Sandbox was never ready.
// Recover creation controls only from an explicit unfinished preparation stage.
export function isUnfinishedCreation(sandbox: Session): boolean {
  if (
    sandbox.incompatibility ||
    sandbox.deletion_phase ||
    ["checking_close", "deleting", "deleted"].includes(sandbox.status) ||
    sandbox.ready_for_work === true
  )
    return false;
  const preparation = sandbox.project_preparation?.state;
  return (
    sandbox.status === "provisioning" ||
    preparation === "pending" ||
    preparation === "running" ||
    preparation === "failed" ||
    (sandbox.ready_for_work === false &&
      [
        "resolving_tools",
        "preparing_tools",
        "preparing_services",
        "creating_workspace",
        "preparing_workspace",
        "cloning_repository",
        "project_preparation",
        "finishing_setup",
        "starting_initial_tab",
        "starting_terminal",
        "starting_codex",
      ].includes(sandbox.provisioning?.stage ?? ""))
  );
}
