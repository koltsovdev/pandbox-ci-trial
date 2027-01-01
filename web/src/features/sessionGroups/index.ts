import { createContext, useContext } from "react";

export const maxSessionGroups = 50;
export const maxSessionGroupNameChars = 80;

export type SessionGroup = { id: string; name: string; session_ids: string[] };

export type SessionGroups = {
  status: "loading" | "ready" | "unavailable" | "unsupported";
  groups: SessionGroup[];
  busy: boolean;
  error: string;
  create(name: string, sessionID?: string): void;
  rename(id: string, name: string): void;
  remove(id: string): void;
  moveGroup(id: string, beforeID: string | null): void;
  moveSession(sessionID: string, groupID: string | null): void;
  refresh(revision?: number): void;
};

const noop = () => {};
export const SessionGroupsContext = createContext<SessionGroups>({
  status: "unsupported", groups: [], busy: false, error: "",
  create: noop, rename: noop, remove: noop, moveGroup: noop, moveSession: noop, refresh: noop,
});

export function useSessionGroups(): SessionGroups {
  return useContext(SessionGroupsContext);
}
