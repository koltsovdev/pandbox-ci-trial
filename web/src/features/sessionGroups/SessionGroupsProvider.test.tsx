// @vitest-environment jsdom
import { act, cleanup, fireEvent, renderHook, waitFor } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { api, APIError, type SessionGroupSettings } from "../../api";
import { applyGroupEdit } from "./edits";
import { useSessionGroups, type SessionGroup } from "./index";
import { SessionGroupsProvider } from "./SessionGroupsProvider";

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});

const group = (id: string, ...session_ids: string[]): SessionGroup => ({ id, name: id, session_ids });
const initial = [group("a", "hidden", "moving"), group("b", "unseen")];
const failure = (status: number) => new APIError({ status, body: {}, message: "Request failed" });
const renderGroups = () => renderHook(useSessionGroups, { wrapper: SessionGroupsProvider }).result;

async function ready() {
  const result = renderGroups();
  await waitFor(() => expect(result.current.status).toBe("ready"));
  return result;
}

it("creates and assigns in one write, preserving hidden sessions and using the saved list", async () => {
  const read = vi.spyOn(api, "sessionGroups").mockResolvedValue({ revision: 1, groups: initial });
  const write = vi.spyOn(api, "saveSessionGroups").mockImplementation(async (_, groups) => ({
    revision: 2, groups: [...groups.slice(0, 2), { ...groups[2], session_ids: [] }],
  }));
  const result = await ready();
  const refresh = result.current.refresh;
  await act(async () => result.current.create(" New ", "moving"));
  expect(write).toHaveBeenCalledTimes(1);
  const created = write.mock.calls[0][1][2];
  expect(created.id).toMatch(/^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/);
  expect(write).toHaveBeenCalledWith(1, [group("a", "hidden"), initial[1],
    { id: created.id, name: "New", session_ids: ["moving"] }], expect.any(AbortSignal));
  expect(result.current.groups[2].session_ids).toEqual([]);
  expect(result.current.refresh).toBe(refresh);
  act(() => refresh(2));
  expect(read).toHaveBeenCalledTimes(1);
});

it("rereads after a conflict and replays only the move on the complete newer list", async () => {
  vi.spyOn(api, "sessionGroups").mockResolvedValueOnce({ revision: 1, groups: initial })
    .mockResolvedValueOnce({ revision: 3, groups: [...initial, group("remote", "another")] });
  const write = vi.spyOn(api, "saveSessionGroups").mockRejectedValueOnce(failure(409))
    .mockImplementation(async (revision, groups) => ({ revision: revision + 1, groups }));
  const result = await ready();
  await act(async () => result.current.moveSession("moving", "b"));
  const wanted = [group("a", "hidden"), group("b", "unseen", "moving"), group("remote", "another")];
  expect(write).toHaveBeenCalledTimes(2);
  expect(write).toHaveBeenLastCalledWith(3, wanted, expect.any(AbortSignal));
  expect(result.current.groups).toEqual(wanted);
});

it("recognizes a committed create after losing its response", async () => {
  let saved = { revision: 1, groups: initial };
  const read = vi.spyOn(api, "sessionGroups").mockImplementation(async () => saved);
  const write = vi.spyOn(api, "saveSessionGroups").mockImplementation(async (_, groups) => {
    saved = { revision: 2, groups };
    throw new TypeError("Connection closed");
  });
  const result = await ready();
  await act(async () => result.current.create("New", "moving"));
  expect(read).toHaveBeenCalledTimes(2);
  expect(write).toHaveBeenCalledTimes(1);
  expect(result.current.groups).toEqual(saved.groups);
  expect(result.current.error).toBe("");
});

it("creates an empty group when another device already moved the session", async () => {
  const remote = [group("a", "hidden"), group("b", "moving", "unseen")];
  vi.spyOn(api, "sessionGroups").mockResolvedValueOnce({ revision: 1, groups: initial })
    .mockResolvedValueOnce({ revision: 2, groups: remote });
  const write = vi.spyOn(api, "saveSessionGroups").mockRejectedValueOnce(failure(409))
    .mockImplementation(async (revision, groups) => ({ revision: revision + 1, groups }));
  const result = await ready();
  await act(async () => result.current.create("New", "moving"));
  const created = write.mock.calls[0][1][2];
  const expected = [...remote, { id: created.id, name: "New", session_ids: [] }];
  expect(write).toHaveBeenCalledTimes(2);
  expect(write).toHaveBeenLastCalledWith(2, expected, expect.any(AbortSignal));
  expect(result.current.groups).toEqual(expected);
  expect(result.current.error).toBe("");
});

it.each([
  ["rename", [{ ...initial[0], name: "Remote" }, initial[1]]],
  ["remove", [group("a", "added"), initial[1]]],
  ["reorder", [initial[0], group("other"), initial[1]]],
] as const)("reports a %s blocked by changes on another device", async (operation, groups) => {
  const remote = [...groups];
  vi.spyOn(api, "sessionGroups").mockResolvedValueOnce({ revision: 1, groups: initial })
    .mockResolvedValueOnce({ revision: 2, groups: remote });
  const write = vi.spyOn(api, "saveSessionGroups").mockRejectedValueOnce(failure(409));
  const result = await ready();
  await act(async () => {
    if (operation === "rename") result.current.rename("a", "Local");
    else if (operation === "remove") result.current.remove("a");
    else result.current.moveGroup("a", null);
  });
  expect(write).toHaveBeenCalledTimes(1);
  expect(result.current.groups).toEqual(remote);
  expect(result.current.error).toBe("Groups changed on another device. Your change was not saved.");
});

it("protects renamed groups, new members and changed assignments when replaying", () => {
  const renamed = [{ ...initial[0], name: "changed" }, initial[1]];
  expect(applyGroupEdit({ kind: "rename", id: "a", name: "new" }, initial, renamed)).toBeUndefined();
  expect(applyGroupEdit({ kind: "remove", id: "a" }, initial, [group("a", "added"), initial[1]])).toBeUndefined();
  expect(applyGroupEdit({ kind: "remove", id: "a" }, initial, [group("a"), initial[1]])).toEqual([initial[1]]);
  const move = { kind: "moveSession", sessionID: "moving", groupID: null } as const;
  expect(applyGroupEdit(move, initial, [group("b", "moving")])).toBeUndefined();
  expect(applyGroupEdit(move, initial, initial)).toEqual([group("a", "hidden"), initial[1]]);
  expect(applyGroupEdit({ ...move, groupID: "b" }, initial, [initial[0]])).toBeUndefined();
});

it("compares the neighbors of a moved group by ID, not by position", () => {
  const [a, b, c, d] = ["a", "b", "c", "d"].map(id => group(id));
  const original = [a, b, c, d];
  const edit = { kind: "moveGroup", id: "b", beforeID: "d" } as const;
  const x = group("x");
  expect(applyGroupEdit(edit, original, [x, ...original])).toEqual([x, a, c, b, d]);
  expect(applyGroupEdit(edit, original, [x, b, c, d])).toBeUndefined();
  expect(applyGroupEdit(edit, original, [a, b, x, c, d])).toBeUndefined();
  expect(applyGroupEdit(edit, original, [a, b, c])).toBeUndefined();
  expect(applyGroupEdit({ ...edit, beforeID: null }, original, original)).toEqual([a, c, d, b]);
});

function slowFirstWrite() {
  let finish!: () => void;
  let refuse!: (reason: unknown) => void;
  const write = vi.spyOn(api, "saveSessionGroups")
    .mockImplementationOnce((revision, groups) => new Promise((resolve, reject) => {
      finish = () => resolve({ revision: revision + 1, groups });
      refuse = reject;
    }))
    .mockImplementation(async (revision, groups) => ({ revision: revision + 1, groups }));
  return { write, finish: () => finish(), refuse: (status: number) => refuse(failure(status)) };
}

it("shows two quick moves immediately and saves them in order", async () => {
  vi.spyOn(api, "sessionGroups").mockResolvedValue({ revision: 1, groups: initial });
  const { write, finish } = slowFirstWrite();
  const result = await ready();
  act(() => result.current.moveSession("moving", "b"));
  const first = [group("a", "hidden"), group("b", "unseen", "moving")];
  expect(result.current.groups).toEqual(first);
  act(() => result.current.moveSession("moving", null));
  const second = [group("a", "hidden"), group("b", "unseen")];
  expect(result.current.groups).toEqual(second);
  expect(result.current.busy).toBe(true);
  expect(write).toHaveBeenCalledTimes(1);
  expect(write).toHaveBeenCalledWith(1, first, expect.any(AbortSignal));
  await act(async () => finish());
  expect(write).toHaveBeenCalledTimes(2);
  expect(write).toHaveBeenLastCalledWith(2, second, expect.any(AbortSignal));
  expect(result.current.groups).toEqual(second);
  expect(result.current.busy).toBe(false);
});

it("accepts another session into a group whose create has not returned", async () => {
  vi.spyOn(api, "sessionGroups").mockResolvedValue({ revision: 1, groups: initial });
  const { write, finish } = slowFirstWrite();
  const result = await ready();
  act(() => result.current.create("New", "moving"));
  const created = result.current.groups[2];
  act(() => result.current.moveSession("unseen", created.id));
  const expected = [group("a", "hidden"), group("b"), { ...created, session_ids: ["moving", "unseen"] }];
  expect(result.current.groups).toEqual(expected);
  expect(write).toHaveBeenCalledTimes(1);
  await act(async () => finish());
  expect(write).toHaveBeenLastCalledWith(2, expected, expect.any(AbortSignal));
  expect(result.current.groups).toEqual(expected);
});

it("rolls back a refused edit without dropping an independent queued move", async () => {
  vi.spyOn(api, "sessionGroups").mockResolvedValue({ revision: 1, groups: initial });
  const { write, refuse } = slowFirstWrite();
  const result = await ready();
  act(() => result.current.rename("a", "New"));
  act(() => result.current.moveSession("unseen", null));
  await act(async () => refuse(400));
  expect(write).toHaveBeenCalledTimes(2);
  expect(write).toHaveBeenLastCalledWith(1, [initial[0], group("b")], expect.any(AbortSignal));
  expect(result.current.groups).toEqual([initial[0], group("b")]);
  expect(result.current.error).not.toBe("");
});

it("rereads after a 503 on PUT and retries an unchanged intent only once", async () => {
  const read = vi.spyOn(api, "sessionGroups").mockResolvedValue({ revision: 1, groups: initial });
  const write = vi.spyOn(api, "saveSessionGroups").mockRejectedValue(failure(503));
  const result = await ready();
  await act(async () => result.current.remove("a"));
  expect(write).toHaveBeenCalledTimes(2);
  expect(read).toHaveBeenCalledTimes(3);
  expect(result.current.groups).toEqual(initial);
  expect(result.current.status).toBe("ready");
  expect(result.current.error).toBe("Group changes could not be confirmed.");
});

it("waits for a write before fetching the newest requested revision", async () => {
  let finish!: (saved: SessionGroupSettings) => void;
  const remote = [group("remote")];
  const read = vi.spyOn(api, "sessionGroups").mockResolvedValueOnce({ revision: 1, groups: initial })
    .mockResolvedValueOnce({ revision: 4, groups: remote });
  vi.spyOn(api, "saveSessionGroups").mockImplementationOnce(() => new Promise(resolve => { finish = resolve; }));
  const result = await ready();
  act(() => {
    result.current.rename("a", "New");
    result.current.refresh(4);
    result.current.refresh(2);
  });
  expect(result.current.busy).toBe(true);
  expect(read).toHaveBeenCalledTimes(1);
  await act(async () => finish({ revision: 2, groups: initial }));
  expect(read).toHaveBeenCalledTimes(2);
  expect(result.current.groups).toEqual(remote);
  expect(result.current.busy).toBe(false);
});

it("covers a snapshot completed during the initial read without concurrent reads", async () => {
  let finish!: (saved: SessionGroupSettings) => void;
  const read = vi.spyOn(api, "sessionGroups").mockImplementationOnce(() => new Promise(resolve => { finish = resolve; }))
    .mockResolvedValueOnce({ revision: 1, groups: initial });
  const result = renderGroups();
  act(() => result.current.refresh());
  expect(read).toHaveBeenCalledTimes(1);
  await act(async () => finish({ revision: 0, groups: [] }));
  expect(result.current.groups).toEqual(initial);
  expect(read).toHaveBeenCalledTimes(2);
});

it.each(["read", "write"])("retains groups but blocks writes after a 503 on %s until a successful read", async operation => {
  const read = vi.spyOn(api, "sessionGroups").mockResolvedValueOnce({ revision: 1, groups: initial });
  read.mockRejectedValueOnce(failure(503));
  read.mockResolvedValueOnce({ revision: 2, groups: [group("remote")] });
  const write = vi.spyOn(api, "saveSessionGroups").mockRejectedValue(failure(503));
  const result = await ready();
  await act(async () => operation === "read" ? result.current.refresh(2) : result.current.remove("b"));
  expect(result.current.status).toBe("unavailable");
  expect(result.current.groups).toEqual(initial);
  act(() => result.current.remove("a"));
  expect(write).toHaveBeenCalledTimes(operation === "read" ? 0 : 1);
  await act(async () => { fireEvent.focus(window); });
  expect(result.current.status).toBe("ready");
  expect(result.current.groups).toEqual([group("remote")]);
});

it("recognizes an older server and never writes to it", async () => {
  const read = vi.spyOn(api, "sessionGroups").mockRejectedValue(failure(404));
  const write = vi.spyOn(api, "saveSessionGroups");
  const result = renderGroups();
  await waitFor(() => expect(result.current.status).toBe("unsupported"));
  act(() => { result.current.refresh(); result.current.create("New"); });
  expect(read).toHaveBeenCalledTimes(1);
  expect(write).not.toHaveBeenCalled();
});
