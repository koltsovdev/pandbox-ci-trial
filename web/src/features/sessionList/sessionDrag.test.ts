// @vitest-environment jsdom
import { cleanup, fireEvent, renderHook } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import type { OwnerView, Session } from "../../api";
import { useSessionListDrag } from "./useSessionListDrag";

afterEach(() => {
  cleanup();
  document.body.replaceChildren();
});

const mouse = { pointerId: 1, pointerType: "mouse", isPrimary: true, button: 0, clientX: 50, clientY: 30 };

function setup(editable = true) {
  const nav = document.createElement("nav");
  nav.innerHTML = `
    <section data-group-id="one"><h3><button data-group-heading></button></h3>
      <div class="session-row"><button data-sandbox-id="a" data-terminal-id="tab"></button></div>
    </section>
    <section data-group-id="two"><h3><button data-group-heading data-section-key="group:two"></button></h3></section>
    <section data-other></section>`;
  const createRow = document.createElement("div");
  createRow.getBoundingClientRect = () => new DOMRect(0, -100, 200, 44);
  document.body.append(createRow, nav);
  nav.setPointerCapture = vi.fn();
  nav.hasPointerCapture = () => false;
  nav.getBoundingClientRect = () => new DOMRect(0, 0, 200, 250);
  Array.from(nav.children).forEach((el, i) => {
    el.getBoundingClientRect = () => new DOMRect(0, i * 50, 200, 50);
  });
  const groups = [{ id: "one", name: "One", session_ids: ["a", "b"] }, { id: "two", name: "Two", session_ids: [] }];
  const sandboxes = ["a", "b"].map((id, i) => ({ id, created_at: "2026-01-0" + (2 - i) } as Session));
  const view: OwnerView = { session_group: "groups", session_show: "all", group_by_repository: false, hidden_feed_sources: [] };
  const settings = {
    status: "ready" as const, groups, busy: false, error: "", refresh: vi.fn(), create: vi.fn(),
    moveGroup: vi.fn(), moveSession: vi.fn(), rename: vi.fn(), remove: vi.fn(),
  };
  const beginCreate = vi.fn();
  const navRef = { current: nav };
  const createRowRef = { current: createRow as HTMLElement | null };
  const hook = renderHook(({ groups, sandboxes }) => useSessionListDrag({
    navRef, createRowRef, groups, sandboxes, view, editable, groupSettings: settings, beginCreate, selectedSandbox: null, repositories: [],
  }), { initialProps: { groups, sandboxes } });
  const row = nav.querySelector("button[data-sandbox-id]")!;
  const move = (clientY: number) => fireEvent.pointerMove(window, { ...mouse, clientY });
  const up = (clientY: number) => fireEvent.pointerUp(window, { ...mouse, clientY });
  return { ...hook, ...settings, createRowRef, nav, row, move, up, beginCreate, sandboxes };
}

it("takes a whole sandbox at five pixels, previews its sorted slot and commits only on release", () => {
  const { nav, row, move, up, moveSession, result } = setup();
  fireEvent.pointerDown(row, mouse);
  move(34);
  expect(nav.setPointerCapture).not.toHaveBeenCalled();
  move(35);
  expect(nav.setPointerCapture).toHaveBeenCalledWith(1);
  expect(result.current.sections.at(-1)?.key).toBe("other");
  move(70);
  expect(result.current.sections[1].sessions.map(s => s.id)).toEqual(["a"]);
  expect(nav.querySelector("[data-drop-target]")?.getAttribute("data-group-id")).toBe("two");
  expect(moveSession).not.toHaveBeenCalled();
  up(70);
  expect(moveSession).toHaveBeenCalledExactlyOnceWith("a", "two");
  expect(fireEvent.click(row, { detail: 1 })).toBe(false);
  expect(fireEvent.click(row, { detail: 1 })).toBe(true);
  expect(document.activeElement).toBe(row);
});

it("offers naming on New group and moves to Other without a group id", () => {
  const { row, move, up, moveSession, beginCreate, result } = setup();
  fireEvent.pointerDown(row, mouse);
  move(-20);
  expect(result.current.draggingSession).toBe(true);
  expect(result.current.overNewGroup).toBe(false);
  move(-80);
  expect(result.current.overNewGroup).toBe(true);
  up(-80);
  expect(beginCreate).toHaveBeenCalledWith({ sessionID: "a", terminalID: "tab" });
  expect(moveSession).not.toHaveBeenCalled();
  fireEvent.pointerDown(row, mouse);
  move(170);
  up(170);
  expect(moveSession).toHaveBeenCalledExactlyOnceWith("a", null);
});

it("skips unavailable headings and the disabled New group drop target", () => {
  const { nav, row, move, up, beginCreate, moveGroup, createRowRef } = setup();
  const heading = nav.querySelector("[data-group-heading]")!;
  heading.setAttribute("aria-disabled", "true");
  fireEvent.pointerDown(heading, mouse);
  move(80);
  up(80);
  expect(moveGroup).not.toHaveBeenCalled();

  fireEvent.pointerDown(row, mouse);
  move(-80);
  createRowRef.current = null;
  up(-80);
  expect(beginCreate).not.toHaveBeenCalled();
});

it("lets a group scroll up and move to first over Sessions while excluding session drops", async () => {
  const { nav, move, up, moveGroup, moveSession, row } = setup();
  const title = document.createElement("div");
  title.className = "nav-heading";
  title.getBoundingClientRect = () => new DOMRect(0, 0, 200, 20);
  nav.prepend(title);
  nav.scrollTop = 10;
  fireEvent.pointerDown(nav.querySelector('[data-group-id="two"] button')!, mouse);
  move(10);
  await new Promise(requestAnimationFrame);
  expect(nav.scrollTop).toBeLessThan(10);
  up(10);
  expect(moveGroup).toHaveBeenCalledExactlyOnceWith("two", "one");

  nav.scrollTop = 10;
  fireEvent.pointerDown(row, mouse);
  move(10);
  await new Promise(requestAnimationFrame);
  expect(nav.scrollTop).toBe(10);
  expect(nav.querySelector("[data-drop-target]")).toBeNull();
  up(10);
  expect(moveSession).not.toHaveBeenCalled();
});

it("reorders headings without changing saved groups during preview", () => {
  const { nav, move, up, moveGroup, result, groups } = setup();
  fireEvent.pointerDown(nav.querySelector("[data-group-heading]")!, mouse);
  move(-80);
  expect(result.current.draggingSession).toBe(false);
  expect(result.current.overNewGroup).toBe(false);
  move(80);
  expect(groups[0].id).toBe("one");
  expect(result.current.sections[0].groupID).toBe("two");
  expect(moveGroup).not.toHaveBeenCalled();
  up(80);
  expect(moveGroup).toHaveBeenCalledExactlyOnceWith("one", null);
});

it.each(["escape", "outside", "blur", "pointercancel", "removed", "reordered", "moved"])("cancels on %s", reason => {
  const { nav, row, move, moveSession, up, rerender, groups, sandboxes } = setup();
  fireEvent.pointerDown(row, mouse);
  move(70);
  expect(nav.querySelector(".session-drag-card")).toBeTruthy();
  switch (reason) {
    case "escape": expect(fireEvent.keyDown(row, { key: "Escape" })).toBe(false); break;
    case "outside": up(260); break;
    case "blur": fireEvent.blur(window); break;
    case "pointercancel": fireEvent.pointerCancel(window, mouse); break;
    case "removed": rerender({ groups: groups.slice(0, 1), sandboxes }); break;
    case "reordered": rerender({ groups: [...groups].reverse(), sandboxes }); break;
    case "moved": rerender({ groups: groups.map(g => ({ ...g, session_ids: [] })), sandboxes }); break;
  }
  expect(nav.querySelector(".session-drag-card")).toBeNull();
  up(70);
  expect(moveSession).not.toHaveBeenCalled();
});

it.each([{ pointerType: "touch" }, { button: 2 }, { isPrimary: false }, { editable: false }])("does not drag with %o", options => {
  const { nav, row, move, up, moveSession } = setup(!("editable" in options));
  fireEvent.pointerDown(row, { ...mouse, ...options });
  move(70);
  up(70);
  expect(nav.setPointerCapture).not.toHaveBeenCalled();
  expect(moveSession).not.toHaveBeenCalled();
});

it("freezes activity order under the mouse without freezing live data", () => {
  const { nav, rerender, result, groups, sandboxes } = setup();
  fireEvent.pointerEnter(nav, mouse);
  const updated = { ...sandboxes[1], last_activity_at: "2026-01-03", display_title: "Updated" };
  rerender({ groups, sandboxes: [sandboxes[0], updated] });
  expect(result.current.sessions[1]).toBe(updated);
  fireEvent.pointerLeave(nav, mouse);
  expect(result.current.sessions[0]).toBe(updated);
});
