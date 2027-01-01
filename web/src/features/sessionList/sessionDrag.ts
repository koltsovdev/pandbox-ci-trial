import type { RefObject } from "react";
import { applyGroupEdit, membership, type GroupEdit } from "../sessionGroups/edits";
import type { SessionGroup } from "../sessionGroups";

export type Source = { sessionID: string; terminalID?: string } | { groupID: string };
export const newGroup = Symbol("New group");
// A group id means "before this group" for a heading and "into this
// group" for a sandbox. null means the end or Other, respectively.
type Drop = string | null | typeof newGroup;
export type Preview = { source: Source; drop?: Drop };

// Only group order is manual. Let the normal list projection place a moved
// sandbox, with all its terminal tabs, according to the current sort.
export function previewGroups(groups: SessionGroup[], { source, drop }: Preview) {
  if (drop === undefined || drop === newGroup) return groups;
  const edit: GroupEdit = "groupID" in source
    ? { kind: "moveGroup", id: source.groupID, beforeID: drop }
    : { kind: "moveSession", sessionID: source.sessionID, groupID: drop };
  return applyGroupEdit(edit, groups, groups) ?? groups;
}

type Point = { clientX: number; clientY: number };

function inside(nav: HTMLElement, { clientX: x, clientY: y }: Point) {
  const box = nav.getBoundingClientRect();
  return x >= box.left && x < box.right && y >= box.top && y < box.bottom;
}

function destination(nav: HTMLElement, createRow: HTMLElement | null, source: Source, point: Point): Drop | undefined {
  if ("sessionID" in source && createRow && inside(createRow, point)) return newGroup;
  if (!inside(nav, point)) return;
  const y = point.clientY;
  if ("groupID" in source) {
    for (const group of nav.querySelectorAll<HTMLElement>("section[data-group-id]")) {
      if (group.dataset.groupId === source.groupID) continue;
      const box = group.getBoundingClientRect();
      if (y < box.top + box.height / 2) return group.dataset.groupId;
    }
    return null;
  }
  if (y < (nav.querySelector(".nav-heading")?.getBoundingClientRect().bottom ?? 0)) return;
  const sections = [...nav.querySelectorAll<HTMLElement>("section[data-group-id], section[data-other]")];
  const target = sections.reverse().find(section => section.getBoundingClientRect().top <= y);
  if (target) return target.dataset.groupId ?? null;
}

function dragCard(nav: HTMLElement, button: HTMLElement) {
  const card = document.createElement("div");
  card.className = "sidebar-project session-drag-card";
  card.inert = true;
  card.setAttribute("aria-hidden", "true");
  const row = button.closest("h3, .session-row, .sandbox-heading") ?? button;
  const copy = row.cloneNode(true) as HTMLElement;
  if (row.closest('[data-sidebar-kind="api"]')) copy.dataset.sidebarKind = "api";
  copy.querySelector("[data-list-menu]")?.remove();
  for (const node of [copy, ...copy.querySelectorAll("*")]) {
    for (const attr of ["id", "data-sandbox-id", "data-terminal-id"]) node.removeAttribute(attr);
  }
  card.append(copy);
  const box = row.getBoundingClientRect();
  card.style.width = box.width + "px";
  nav.append(card);
  return { card, box };
}

export type ListState = {
  enabled: boolean;
  groups: SessionGroup[];
  sessions: { id: string }[];
  preview: (value?: Preview) => void;
  finish: (source: Source, drop?: Drop) => void;
};

export function listenForDrag(nav: HTMLElement, createRowRef: RefObject<HTMLElement | null>, read: () => ListState) {
  let abort: (() => void) | undefined;
  let validate: (() => void) | undefined;
  let suppressClick = false;

  function down(event: PointerEvent) {
    suppressClick = false;
    if (!read().enabled || abort || event.pointerType !== "mouse" || event.button !== 0 || !event.isPrimary) return;
    if (!(event.target instanceof Element) || event.target.closest("input, [data-list-menu]")) return;
    const button = event.target.closest<HTMLElement>("button[data-sandbox-id], button[data-group-heading]");
    if (!button || button.matches(":disabled") || button.ariaDisabled === "true") return;
    const { sandboxId, terminalId } = button.dataset;
    const groupID = button.closest<HTMLElement>("section[data-group-id]")?.dataset.groupId;
    if (!sandboxId && !groupID) return;
    const source: Source = sandboxId ? { sessionID: sandboxId, terminalID: terminalId } : { groupID: groupID! };
    const projects = !sandboxId && button.closest<HTMLElement>(".sidebar-projects");
    const groups = read().groups;
    const home = sandboxId ? membership(groups, sandboxId) : groups[groups.findIndex(g => g.id === groupID) + 1]?.id ?? null;
    const pointer = event.pointerId;
    const listeners = new AbortController();
    const { signal } = listeners;
    let ghost: ReturnType<typeof dragCard> | undefined;
    let frame = 0;
    let point = event;
    let last: Drop | undefined;

    function place() {
      const drop = destination(nav, createRowRef.current, source, point);
      if (drop === last) return;
      last = drop;
      read().preview({ source, drop });
    }
    function scroll() {
      frame = 0;
      if (!inside(nav, point)) return;
      const box = nav.getBoundingClientRect();
      const top = nav.querySelector(".nav-heading")?.getBoundingClientRect().bottom ?? box.top;
      if ("sessionID" in source && point.clientY < top) return;
      const dy = point.clientY < top + 24 ? -6 : point.clientY > box.bottom - 24 ? 6 : 0;
      const before = nav.scrollTop;
      nav.scrollTop += dy;
      if (before !== nav.scrollTop) {
        place();
        frame = requestAnimationFrame(scroll);
      }
    }
    function move(e: PointerEvent) {
      if (e.pointerId !== pointer) return;
      point = e;
      const dx = e.clientX - event.clientX, dy = e.clientY - event.clientY;
      if (!ghost) {
        if (Math.hypot(dx, dy) < 5) return;
        if (!button?.isConnected) return cancel();
        nav.setPointerCapture(pointer);
        suppressClick = true;
        ghost = dragCard(nav, button);
        // Keep the scroll range while folding, then put the missing height
        // above the headings so a sideways lift keeps the original slot.
        if (projects) projects.style.minHeight = projects.getBoundingClientRect().height + "px";
        nav.dataset.listDrag = sandboxId ? "session" : "group";
        if (projects) {
          const shift = ghost.box.top - button.getBoundingClientRect().top;
          projects.style.setProperty("--drag-offset", shift + "px");
        }
        read().preview({ source });
      }
      place();
      const target = last === newGroup ? createRowRef.current?.getBoundingClientRect() : undefined;
      const left = target ? target.left + (target.width - ghost.box.width) / 2 : ghost.box.left + dx;
      const top = target ? target.bottom + 5 : ghost.box.top + dy;
      ghost.card.style.transform = `translate(${left}px, ${top}px)`;
      if (!frame) frame = requestAnimationFrame(scroll);
    }
    function end(drop?: Drop) {
      abort = validate = undefined;
      listeners.abort();
      if (!ghost) return;
      cancelAnimationFrame(frame);
      ghost.card.remove();
      delete nav.dataset.listDrag;
      if (projects) {
        projects.style.removeProperty("min-height");
        projects.style.removeProperty("--drag-offset");
      }
      if (nav.hasPointerCapture(pointer)) nav.releasePointerCapture(pointer);
      read().finish(source, drop === home ? undefined : drop);
    }
    function up(e: PointerEvent) {
      if (e.pointerId !== pointer) return;
      // The preview itself can move a section under a stationary pointer.
      // The external target can become unavailable without pointer movement.
      if (ghost && (last === newGroup || e.clientX !== point.clientX || e.clientY !== point.clientY)) {
        last = destination(nav, createRowRef.current, source, e);
      }
      end(last);
    }
    function key(e: KeyboardEvent) {
      if (!ghost || e.key !== "Escape") return;
      e.preventDefault();
      e.stopPropagation();
      cancel();
    }
    function interrupted(e: PointerEvent) { if (e.pointerId === pointer) cancel(); }
    function cancel() { end(); }
    abort = cancel;
    validate = () => {
      const now = read();
      if (!now.enabled || groups.length !== now.groups.length || groups.some((g, i) => g.id !== now.groups[i].id)
        || (sandboxId && (!now.sessions.some(s => s.id === sandboxId) || membership(now.groups, sandboxId) !== home))) cancel();
    };
    window.addEventListener("pointermove", move, { signal });
    window.addEventListener("pointerup", up, { signal });
    window.addEventListener("pointercancel", interrupted, { signal });
    window.addEventListener("blur", cancel, { signal });
    window.addEventListener("keydown", key, { capture: true, signal });
    nav.addEventListener("lostpointercapture", interrupted, { signal });
  }

  function click(e: MouseEvent) {
    if (!suppressClick || !e.detail) return;
    suppressClick = false;
    e.preventDefault();
    e.stopPropagation();
  }
  nav.addEventListener("pointerdown", down);
  nav.addEventListener("click", click, true);
  return {
    validate: () => validate?.(),
    dispose() {
      abort?.();
      nav.removeEventListener("pointerdown", down);
      nav.removeEventListener("click", click, true);
    },
  };
}
