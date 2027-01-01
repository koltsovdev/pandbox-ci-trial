// @vitest-environment jsdom
import { act, renderHook } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import type { Session } from "../../api";
import { deletedNoticeMs, isAutomaticCleanup, useDeletionOutcomes } from "./useDeletionOutcomes";

const ready: Session = { id: "dubai", display_title: "Work", display_identity: { name: "dubai" } as Session["display_identity"], status: "ready", ready_for_work: true, capabilities: [], created_at: "2026-12-30T10:00:00Z" };
const deleting: Session = { ...ready, status: "checking_close", deletion_phase: "inspect_close", operation_id: "op", deletion_requested_at: "2026-12-30T11:00:00Z" };
const blocked: Session = { ...deleting, deletion_error: "runtime_unavailable" };

function setup(session: Session) {
  const view = renderHook(({ sessions, open }: { sessions: Session[]; open?: string }) => useDeletionOutcomes(sessions, open), { initialProps: { sessions: [session] } as { sessions: Session[]; open?: string } });
  return {
    get now() { return view.result.current; },
    accept: (operation?: string) => act(() => view.result.current.accept("dubai", operation)),
    show: (session?: Session, open?: string) => view.rerender({ sessions: session ? [session] : [], open }),
  };
}
afterEach(() => vi.useRealTimers());

it("does not take a slow deletion, or one the workspace has not shown yet, for a failure", () => {
  const view = setup(ready);
  view.accept("op");
  view.show({ ...ready, operation_id: "older" });
  expect(view.now.undeleted).toBeUndefined();
  view.show(deleting);
  view.show({ ...deleting, status: "deleting", deletion_phase: "delete_resources" });
  expect(view.now.undeleted).toBeUndefined();
  view.show();
  expect(view.now.undeleted).toBeUndefined();
  expect(view.now.startedHere("dubai")).toBe(true);
});

it.each([["refused before any progress was seen", [{ ...ready, operation_id: "op" }]], ["refused", [deleting, ready]], ["blocked", [deleting, blocked]]])(
  "reports a deletion that was %s until its sandbox is open", (_, states) => {
    const view = setup(ready);
    view.accept("op");
    for (const state of states) view.show(state);
    expect(view.now.undeleted?.id).toBe("dubai");
    view.show(states.at(-1), "dubai");
    expect(view.now.undeleted).toBeUndefined();
    view.show(states.at(-1));
    expect(view.now.undeleted).toBeUndefined();
  });

it("keeps a reported failure through a retry and drops it with the sandbox", () => {
  const view = setup(ready);
  view.accept("op");
  view.show(blocked);
  view.show(deleting);
  expect(view.now.undeleted?.id).toBe("dubai");
  view.show();
  expect(view.now.undeleted).toBeUndefined();
});

it("does not report the old error of a deletion that is being forced", () => {
  const view = setup(blocked);
  view.accept("op");
  expect(view.now.undeleted).toBeUndefined();
  view.show(deleting);
  view.show(blocked);
  expect(view.now.undeleted?.id).toBe("dubai");
});

it("reports an error that the workspace shows before the answer to the request", async () => {
  const view = setup(deleting);
  let answer = () => {};
  const work = view.now.request("dubai", () => new Promise(done => { answer = done; }));
  view.show(blocked);
  view.accept("op");
  answer();
  await work;
  expect(view.now.undeleted?.id).toBe("dubai");
});

it("reports nothing about deletions of another device", () => {
  const view = setup(deleting);
  view.show(ready);
  expect(view.now.undeleted).toBeUndefined();
  expect(view.now.startedHere("dubai")).toBe(false);
});

it("owns a deletion from its request on", async () => {
  const view = setup(ready);
  let answer = () => {};
  const work = view.now.request("dubai", () => new Promise(done => { answer = done; }));
  expect(view.now.startedHere("dubai")).toBe(true);
  answer();
  await work;
  expect(view.now.startedHere("dubai")).toBe(false);
});

it("announces a deletion for three seconds", () => {
  vi.useFakeTimers();
  const view = setup(ready);
  act(() => view.now.announce(ready));
  expect(view.now.deleted).toEqual({ name: "dubai" });
  act(() => { vi.advanceTimersByTime(deletedNoticeMs); });
  expect(view.now.deleted).toBeUndefined();
});

it.each([
  [{ ...ready, status: "failed" }, true],
  [{ ...ready, status: "deleting" }, true],
  [{ ...ready, status: "provisioning", ready_for_work: false }, true],
  [ready, false],
  [{ ...deleting, status: "failed" }, false],
])("tells the server's own cleanup from a requested deletion", (session, automatic) => {
  expect(isAutomaticCleanup(session)).toBe(automatic);
});
