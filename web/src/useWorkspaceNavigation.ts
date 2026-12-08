import { useCallback, useLayoutEffect, useRef, useState } from "react";
import { newIdentity } from "./identity";
import {
  createWorkspaceHistoryEntry,
  parseWorkspaceRoute,
  readWorkspaceHistoryEntry,
  workspaceHistoryOffset,
  workspaceHistoryState,
  workspaceRoutePath,
  type WorkspaceHistoryEntry,
  type WorkspaceRoute,
} from "./workspaceNavigation";

type NavigationMode = "push" | "replace" | "pop";
type RouteView = { route: WorkspaceRoute; revision: number };
type NavigationHooks = {
  confirmLeave: () => boolean;
  accepted: (previous: WorkspaceRoute, next: WorkspaceRoute, mode: NavigationMode) => void;
};

function changesRoute(previous: WorkspaceRoute, next: WorkspaceRoute) {
  return workspaceRoutePath(previous) !== workspaceRoutePath(next);
}

function readRoute() {
  return parseWorkspaceRoute(window.location.pathname, window.location.search);
}

function matchesLocation(route: WorkspaceRoute) {
  return window.location.pathname + window.location.search === workspaceRoutePath(route);
}

function writeEntry(route: WorkspaceRoute, entry: WorkspaceHistoryEntry, mode: "push" | "replace") {
  const path = workspaceRoutePath(route);
  if (mode === "push") {
    window.history.pushState(workspaceHistoryState(entry), "", path);
  } else {
    window.history.replaceState({ ...window.history.state, ...workspaceHistoryState(entry) }, "", path);
  }
}

export function useWorkspaceNavigation(hooks: NavigationHooks) {
  const [view, setView] = useState<RouteView>(() => ({ route: readRoute(), revision: 0 }));
  const current = useRef(view);
  const entry = useRef<WorkspaceHistoryEntry | null>(null);
  const restoring = useRef<WorkspaceHistoryEntry | null>(null);
  const lifecycle = useRef(hooks);
  lifecycle.current = hooks;

  const accept = useCallback((route: WorkspaceRoute, next: WorkspaceHistoryEntry, mode: NavigationMode) => {
    const previous = current.current;
    current.current = { route, revision: previous.revision + 1 };
    entry.current = next;
    lifecycle.current.accepted(previous.route, route, mode);
    setView(current.current);
  }, []);

  const navigate = useCallback((route: WorkspaceRoute, mode: "push" | "replace" = "push") => {
    if (restoring.current) return false;
    const previous = current.current.route;
    if (!changesRoute(previous, route)) return true;
    if (previous.kind === "settings" && previous.section === "profiles" && !lifecycle.current.confirmLeave()) return false;
    const next = mode === "replace" && entry.current ? entry.current : createWorkspaceHistoryEntry(newIdentity(), entry.current);
    writeEntry(route, next, mode);
    accept(route, next, mode);
    return true;
  }, [accept]);

  useLayoutEffect(() => {
    const initial = current.current.route;
    entry.current = readWorkspaceHistoryEntry(window.history.state) ?? createWorkspaceHistoryEntry(newIdentity());
    if (!matchesLocation(initial) || !readWorkspaceHistoryEntry(window.history.state)) {
      writeEntry(initial, entry.current, "replace");
    }
    let restoreFrame = 0;
    const resume = () => {
      if (restoreFrame) window.cancelAnimationFrame(restoreFrame);
      restoreFrame = 0;
      restoring.current = null;
    };
    const restore = (target: WorkspaceHistoryEntry) => {
      restoring.current = target;
      if (restoreFrame) return;
      // Coalesce rapid traversal. Compute the offset from the active entry
      // when the compensation is issued, not from an earlier popstate.
      restoreFrame = window.requestAnimationFrame(() => {
        restoreFrame = 0;
        const active = readWorkspaceHistoryEntry(window.history.state);
        const offset = workspaceHistoryOffset(active, target);
        if (offset !== null) window.history.go(offset);
        else if (active?.key === target.key) resume();
      });
    };
    const onPop = (event: PopStateEvent) => {
      const incoming = readWorkspaceHistoryEntry(event.state);
      const target = restoring.current;
      if (target && incoming?.chain === target.chain) {
        if (incoming.key === target.key) {
          resume();
          return;
        }
        if (workspaceHistoryOffset(incoming, target) !== null) {
          restore(target);
          return;
        }
      }
      resume();
      const route = readRoute();
      const previous = current.current.route;
      const last = entry.current;
      if (last && workspaceHistoryOffset(incoming, last) !== null && changesRoute(previous, route) &&
        previous.kind === "settings" && previous.section === "profiles" && !lifecycle.current.confirmLeave()) {
        restore(last);
        return;
      }
      const next = incoming ?? createWorkspaceHistoryEntry(newIdentity());
      if (!incoming || !matchesLocation(route)) writeEntry(route, next, "replace");
      accept(route, next, "pop");
    };
    window.addEventListener("popstate", onPop);
    return () => {
      resume();
      window.removeEventListener("popstate", onPop);
    };
  }, [accept]);

  const isCurrent = useCallback((revision: number) => !restoring.current && current.current.revision === revision, []);
  return { ...view, current, navigate, isCurrent };
}
