import { isAgentTab } from "../../agents";
import type { OwnerView, Repository, Session, TerminalResource } from "../../api";
import { isUnfinishedCreation } from "../../sessionProjection";
import type { SessionGroup } from "../sessionGroups";

export type SessionSection = {
  key: string;
  title?: string;
  groupID?: string;
  sessions: Session[];
};

const byName = new Intl.Collator("en", { sensitivity: "base", numeric: true });

export function orderSidebarSessions(sessions: Session[], order: NonNullable<OwnerView["session_order"]>, frozenIDs?: readonly string[]) {
  if (order === "name") return [...sessions].sort((a, b) => byName.compare(a.display_title, b.display_title));
  const rank = new Map(frozenIDs?.map((id, index) => [id, index]));
  const time = (s: Session) => Date.parse(order === "created" ? s.created_at : s.last_activity_at ?? s.created_at) || 0;
  // New rows follow the frozen rows. Always render the live session objects.
  return [...sessions].sort((a, b) =>
    (rank.get(a.id) ?? rank.size) - (rank.get(b.id) ?? rank.size) ||
    time(b) - time(a) || Number(a.launch_mode !== "headless") - Number(b.launch_mode !== "headless"));
}

function byRepository(sessions: Session[], repositories: Repository[]) {
  const known = new Map<string, SessionSection>();
  const unavailable: SessionSection = { key: "repository_unavailable", title: "Repository unavailable", sessions: [] };
  const none: SessionSection = { key: "no_repository", title: "No repository", sessions: [] };
  for (const session of sessions) {
    const path = session.repository_path || (session.repository_id &&
      repositories.find(repo => String(repo.id) === session.repository_id)?.path_with_namespace);
    let section = path ? known.get(path) : session.repository_id ? unavailable : none;
    if (!section && path) {
      section = { key: "repository:" + path, title: path, sessions: [] };
      known.set(path, section);
    }
    section?.sessions.push(session);
  }
  const ordered = [...known.values()].sort((a, b) => byName.compare(a.title ?? "", b.title ?? ""));
  return [...ordered, unavailable, none].filter(section => section.sessions.length);
}

function byGroup(sessions: Session[], groups: SessionGroup[], showEmptyOther: boolean) {
  const sections: SessionSection[] = groups.map(({ id, name }) => ({ key: "group:" + id, title: name, groupID: id, sessions: [] }));
  const membership = new Map<string, SessionSection>();
  groups.forEach((group, index) => group.session_ids.forEach(id => membership.set(id, sections[index])));
  const other: SessionSection = { key: "other", title: groups.length ? "Other" : undefined, sessions: [] };
  for (const session of sessions) (membership.get(session.id) ?? other).sessions.push(session);
  if (other.sessions.length || showEmptyOther) sections.push(other);
  return sections;
}

/** Automatic sessions stay out of the list unless the owner shows them or has one open. */
export function hiddenAutomatic(session: Session, view: Pick<OwnerView, "show_automatic">, selected: string | null) {
  return Boolean(session.service_controlled) && !view.show_automatic && session.id !== selected;
}

export function sessionSections({ sandboxes, repositories, groups, view, selectedSandbox, creatingID, frozenIDs, showEmptyOther = false }: {
  sandboxes: Session[]; repositories: Repository[]; groups: SessionGroup[]; view: OwnerView;
  selectedSandbox: string | null; creatingID?: string; frozenIDs?: readonly string[]; showEmptyOther?: boolean;
}) {
  const creating = (s: Session) => s.id === creatingID || isUnfinishedCreation(s);
  const visible = sandboxes.filter(s => !hiddenAutomatic(s, view, selectedSandbox) || creating(s));
  const sessions = orderSidebarSessions(visible, view.session_order ?? view.session_sort ?? "activity", frozenIDs);
  const mode = view.session_group ?? (view.group_by_repository ? "repository" : "none");
  const sections: SessionSection[] = mode === "groups" ? byGroup(sessions, groups, showEmptyOther)
    : mode === "repository" ? byRepository(sessions, repositories) : [{ key: "flat", sessions }];
  return { sessions, sections, creating, hidden: sandboxes.length - sessions.length };
}

export function sectionActivity(sessions: Session[], tabs: Record<string, TerminalResource[]>) {
  const waiting = sessions.filter(s => s.open_questions?.length).length;
  const active = sessions.filter(s => s.launch_mode === "headless"
    ? s.conversation_activity?.background || (s.conversation_activity?.working ?? ((s.active_executions ?? 0) > 0))
    : tabs[s.id]?.some(tab => isAgentTab(tab) && tab.state === "running" && tab.agent?.activity === "working")).length;
  return { waiting, active };
}
