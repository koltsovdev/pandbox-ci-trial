import { useCallback, useRef, useState, type ReactNode } from "react";
import { api, APIError, type SessionGroupSettings } from "../../api";
import { newIdentity } from "../../identity";
import { isAuthInterruption } from "../auth/authOutcome";
import { useProtectedRead } from "../auth/useProtectedRead";
import { applyGroupEdit, type GroupEdit } from "./edits";
import { SessionGroupsContext, type SessionGroup, type SessionGroups } from "./index";

type State = Pick<SessionGroups, "status" | "busy" | "groups" | "error">;
type Worker = {
  refresh(revision?: number): void;
  edit(action: GroupEdit): void;
};

function checked(value: SessionGroupSettings, minimum: number) {
  if (!Number.isSafeInteger(value?.revision) || value.revision < minimum || !Array.isArray(value.groups) ||
    !value.groups.every(group => typeof group?.id === "string" && typeof group.name === "string" &&
      Array.isArray(group.session_ids) && group.session_ids.every(id => typeof id === "string"))) {
    throw new Error("Invalid session groups response.");
  }
  return value;
}

export function SessionGroupsProvider({ children }: { children: ReactNode }) {
  const [state, setState] = useState<State>({ status: "loading", busy: true, groups: [], error: "" });
  const worker = useRef<Worker>(null);
  const refresh = useCallback((revision?: number) => worker.current?.refresh(revision), []);

  useProtectedRead(() => {
    const controller = new AbortController();
    const { signal } = controller;
    const requestSignal = () => AbortSignal.any([signal, AbortSignal.timeout(10_000)]);
    let saved: SessionGroupSettings | undefined;
    let displayed: SessionGroup[] = [];
    const pending: { action: GroupEdit; original: SessionGroup[]; attempts: number }[] = [];
    let required = 0;
    let needsRead = false;
    let busy = false;
    let status: State["status"] = "loading";
    let error = "";

    // Each edit sees the optimistic result of the preceding ones. Only the
    // first edit goes into a PUT, based on the latest confirmed list.
    function publish() {
      if (signal.aborted) return;
      displayed = saved?.groups ?? [];
      if (status === "ready") {
        for (const { action, original } of pending) {
          displayed = applyGroupEdit(action, original, displayed) ?? displayed;
        }
      }
      setState({ status, groups: displayed, busy, error });
    }

    async function run() {
      if (busy || status === "unsupported") return;
      busy = true;
      error = "";
      publish();
      try {
        while (!signal.aborted) {
          // Only consume signals known before starting this GET. A snapshot
          // completed during it can cover a later save.
          if (needsRead || !saved || required > saved.revision) {
            const minimum = Math.max(required, saved?.revision ?? 0);
            needsRead = false;
            saved = checked(await api.sessionGroups(requestSignal()), minimum);
            status = "ready";
            publish();
            continue;
          }
          const edit = pending[0];
          if (!edit) return;
          const groups = applyGroupEdit(edit.action, edit.original, saved.groups);
          if (!groups || groups === saved.groups || edit.attempts === 2) {
            if (!groups) error = "Groups changed on another device. Your change was not saved.";
            else if (groups !== saved.groups) error = "Group changes could not be confirmed.";
            pending.shift();
            publish();
            continue;
          }
          edit.attempts++;
          try {
            const result = await api.saveSessionGroups(saved.revision, groups, requestSignal());
            saved = checked(result, saved.revision + 1);
          } catch (reason) {
            if (signal.aborted || isAuthInterruption(reason)) return;
            if (!(reason instanceof APIError) || reason.status === 409 || reason.status >= 500) {
              // A conflict or lost response requires a fresh base before retrying.
              needsRead = true;
              continue;
            }
            error = "Group changes could not be saved.";
          }
          pending.shift();
          publish();
        }
      } catch (reason) {
        if (signal.aborted || isAuthInterruption(reason)) return;
        status = reason instanceof APIError && reason.status === 404 ? "unsupported" : "unavailable";
        needsRead = status === "unavailable";
        error = needsRead ? "Session groups are unavailable." : "";
      } finally {
        busy = false;
        publish();
      }
    }

    worker.current = {
      refresh(revision) {
        if (revision === undefined) needsRead = true;
        else required = Math.max(required, revision);
        if (needsRead || required > (saved?.revision ?? 0)) void run();
      },
      edit(action) {
        if (status !== "ready") return;
        pending.push({ action, original: displayed, attempts: 0 });
        if (busy) publish();
        else void run();
      },
    };
    const retry = () => { if (needsRead) void run(); };
    window.addEventListener("focus", retry);
    refresh();
    return () => {
      worker.current = null;
      controller.abort();
      window.removeEventListener("focus", retry);
    };
  }, []);

  function edit(action: GroupEdit) {
    worker.current?.edit(action);
  }

  return <SessionGroupsContext.Provider value={{
    ...state, refresh,
    create: (name, sessionID) => edit({ kind: "create", id: newIdentity(), name: name.trim(), sessionID }),
    rename: (id, name) => edit({ kind: "rename", id, name: name.trim() }),
    remove: id => edit({ kind: "remove", id }),
    moveGroup: (id, beforeID) => edit({ kind: "moveGroup", id, beforeID }),
    moveSession: (sessionID, groupID) => edit({ kind: "moveSession", sessionID, groupID }),
  }}>{children}</SessionGroupsContext.Provider>;
}
