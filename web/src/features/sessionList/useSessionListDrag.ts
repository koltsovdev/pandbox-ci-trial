import { useLayoutEffect, useMemo, useRef, useState, type RefObject } from "react";
import type { SessionGroups } from "../sessionGroups";
import { focusSessionRow, type RowTarget } from "./focusSessionRow";
import { sessionSections } from "./sections";
import { listenForDrag, newGroup, previewGroups, type Preview, type ListState } from "./sessionDrag";
import "./sessionDrag.css";

type ListOptions = Parameters<typeof sessionSections>[0] & {
  navRef: RefObject<HTMLElement | null>;
  createRowRef: RefObject<HTMLElement | null>;
  groupSettings: SessionGroups;
  editable: boolean;
  beginCreate: (target: RowTarget) => void;
};

export function useSessionListDrag(options: ListOptions) {
  const { navRef, createRowRef, groupSettings, editable, beginCreate, view, groups, sandboxes, repositories, selectedSandbox, creatingID } = options;
  const [preview, setPreview] = useState<Preview>();
  const [hovered, setHovered] = useState(false);
  const [order, setOrder] = useState<string[]>();
  const restore = useRef<RowTarget | undefined>(undefined);
  const enabled = editable && view.session_group === "groups";
  const freeze = (hovered || !!preview) && (view.session_order ?? view.session_sort ?? "activity") === "activity";
  const list = useMemo(() => sessionSections({
    sandboxes, repositories, selectedSandbox, creatingID, view,
    groups: preview ? previewGroups(groups, preview) : groups,
    frozenIDs: freeze ? order : undefined,
    showEmptyOther: !!preview && "sessionID" in preview.source,
  }), [sandboxes, repositories, selectedSandbox, creatingID, view, groups, preview, freeze, order]);

  // Keep only the order. New rows join at the end while the pointer is
  // here, and all status and title changes keep rendering immediately.
  useLayoutEffect(() => {
    if (!freeze) setOrder(undefined);
    else if (!order || list.sessions.some((s, i) => order[i] !== s.id) || order.length !== list.sessions.length)
      setOrder(list.sessions.map(s => s.id));
  }, [freeze, list.sessions, order]);

  const state: ListState = {
    enabled, groups, sessions: list.sessions, preview: setPreview,
    finish(source, drop) {
      setPreview(undefined);
      if (drop === newGroup && "sessionID" in source) {
        beginCreate(source);
        return;
      }
      restore.current = source;
      if (drop === undefined || drop === newGroup) return;
      if ("groupID" in source) groupSettings.moveGroup(source.groupID, drop);
      else groupSettings.moveSession(source.sessionID, drop);
    },
  };
  const latest = useRef(state);
  const listener = useRef<ReturnType<typeof listenForDrag> | undefined>(undefined);
  useLayoutEffect(() => {
    latest.current = state;
    listener.current?.validate();
    if (restore.current && !preview) {
      focusSessionRow(navRef.current, restore.current, list.sections);
      restore.current = undefined;
    }
  });
  useLayoutEffect(() => {
    const nav = navRef.current;
    if (!nav) return;
    const enter = (e: PointerEvent) => { if (e.pointerType === "mouse") setHovered(true); };
    const leave = () => setHovered(false);
    nav.addEventListener("pointerenter", enter);
    nav.addEventListener("pointerleave", leave);
    window.addEventListener("blur", leave);
    listener.current = listenForDrag(nav, createRowRef, () => latest.current);
    return () => {
      listener.current?.dispose();
      nav.removeEventListener("pointerenter", enter);
      nav.removeEventListener("pointerleave", leave);
      window.removeEventListener("blur", leave);
    };
  }, [navRef, createRowRef]);

  useLayoutEffect(() => {
    const nav = navRef.current;
    if (!nav) return;
    nav.toggleAttribute("data-can-drag", enabled);
    if (!preview) return;
    const { source, drop } = preview;
    if ("groupID" in source) {
      const group = [...nav.querySelectorAll<HTMLElement>("section[data-group-id]")].find(el => el.dataset.groupId === source.groupID);
      group?.setAttribute("data-drag-space", "");
    } else {
      for (const row of nav.querySelectorAll<HTMLElement>("button[data-sandbox-id]")) {
        if (row.dataset.sandboxId === source.sessionID)
          (row.closest("section[data-sandbox-id]") ?? row.closest(".session-row"))?.setAttribute("data-drag-space", "");
      }
      const target = drop === null ? nav.querySelector("[data-other]")
        : [...nav.querySelectorAll<HTMLElement>("section[data-group-id]")].find(el => el.dataset.groupId === drop);
      target?.setAttribute("data-drop-target", "");
    }
    return () => {
      nav.querySelectorAll("[data-drag-space]").forEach(el => el.removeAttribute("data-drag-space"));
      nav.querySelector("[data-drop-target]")?.removeAttribute("data-drop-target");
    };
  }, [navRef, enabled, preview, list.sections]);
  return { ...list, draggingSession: !!preview && "sessionID" in preview.source, overNewGroup: preview?.drop === newGroup };
}
