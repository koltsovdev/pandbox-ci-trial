import type { SessionGroup } from "./index";

export type GroupEdit =
  | { kind: "create"; id: string; name: string; sessionID?: string }
  | { kind: "rename"; id: string; name: string }
  | { kind: "remove"; id: string }
  | { kind: "moveGroup"; id: string; beforeID: string | null }
  | { kind: "moveSession"; sessionID: string; groupID: string | null };

export function membership(groups: SessionGroup[], sessionID: string) {
  return groups.find(group => group.session_ids.includes(sessionID))?.id ?? null;
}

function assign(groups: SessionGroup[], sessionID: string, target: string | null) {
  return groups.map(group => {
    if (group.id === target) return { ...group, session_ids: [...group.session_ids, sessionID] };
    if (group.session_ids.includes(sessionID)) return { ...group, session_ids: group.session_ids.filter(id => id !== sessionID) };
    return group;
  });
}

// Return latest unchanged if the edit already landed, or undefined if a
// conflicting edit prevents us from applying it safely.
export function applyGroupEdit(edit: GroupEdit, original: SessionGroup[], latest: SessionGroup[]): SessionGroup[] | undefined {
  if (edit.kind === "create") {
    if (latest.some(group => group.id === edit.id)) return latest;
    const groups = [...latest, { id: edit.id, name: edit.name, session_ids: [] }];
    if (!edit.sessionID || membership(original, edit.sessionID) !== membership(latest, edit.sessionID)) return groups;
    return assign(groups, edit.sessionID, edit.id);
  }
  if (edit.kind === "moveSession") {
    const current = membership(latest, edit.sessionID);
    if (current === edit.groupID) return latest;
    if (current !== membership(original, edit.sessionID)) return;
    if (edit.groupID !== null && !latest.some(group => group.id === edit.groupID)) return;
    return assign(latest, edit.sessionID, edit.groupID);
  }

  const was = original.findIndex(group => group.id === edit.id);
  const now = latest.findIndex(group => group.id === edit.id);
  if (now < 0 && edit.kind === "remove") return latest;
  if (was < 0 || now < 0) return;
  const group = latest[now];
  switch (edit.kind) {
    case "rename":
      if (group.name === edit.name) return latest;
      if (group.name !== original[was].name) return;
      return latest.map(item => item === group ? { ...item, name: edit.name } : item);
    case "remove":
      if (group.name !== original[was].name || group.session_ids.some(id => !original[was].session_ids.includes(id))) return;
      return latest.filter(item => item !== group);
    case "moveGroup": {
      if (edit.beforeID === edit.id || (latest[now + 1]?.id ?? null) === edit.beforeID) return latest;
      if (original[was - 1]?.id !== latest[now - 1]?.id || original[was + 1]?.id !== latest[now + 1]?.id) return;
      const reordered = latest.filter(item => item !== group);
      const position = edit.beforeID === null ? reordered.length : reordered.findIndex(item => item.id === edit.beforeID);
      if (position < 0) return;
      reordered.splice(position, 0, group);
      return reordered;
    }
  }
}
