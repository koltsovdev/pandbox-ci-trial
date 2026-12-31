import { describe, expect, it } from "vitest";
import {
  createWorkspaceHistoryEntry,
  parseWorkspaceRoute,
  readWorkspaceHistoryEntry,
  workspaceHistoryOffset,
  workspaceHistoryState,
  workspaceRoutePath,
  type WorkspaceRoute,
} from "./workspaceNavigation";

describe("workspace routes", () => {
  it.each<[WorkspaceRoute, string]>([
    [{ kind: "workspace" }, "/workspace"],
    [{ kind: "questions" }, "/questions"],
    [{ kind: "questions", question: 17 }, "/questions/17"],
    [{ kind: "sandbox", sandboxId: "sandbox-2" }, "/workspace/sandboxes/sandbox-2"],
    [{ kind: "terminal", sandboxId: "sandbox-2", terminalId: "tab-3" }, "/workspace/sandboxes/sandbox-2/tabs/tab-3"],
    [{ kind: "terminal", sandboxId: "100% ready", terminalId: "ask?#" }, "/workspace/sandboxes/100%25%20ready/tabs/ask%3F%23"],
    [{ kind: "settings", section: "account" }, "/settings/account"],
    [{ kind: "settings", section: "profiles" }, "/settings/profiles"],
    [{ kind: "settings", section: "integrations" }, "/settings/integrations"],
    [{ kind: "settings", section: "statistics" }, "/settings/statistics"],
  ])("round-trips %j", (route, path) => {
    expect(workspaceRoutePath(route)).toBe(path);
    expect(parseWorkspaceRoute(path)).toEqual(route);
  });

  it("normalizes the workspace and settings entry points", () => {
    expect(workspaceRoutePath(parseWorkspaceRoute("/"))).toBe("/workspace");
    expect(workspaceRoutePath(parseWorkspaceRoute("/settings"))).toBe("/settings/account");
    expect(workspaceRoutePath(parseWorkspaceRoute("/settings/unknown"))).toBe("/settings/account");
    expect(workspaceRoutePath(parseWorkspaceRoute("/settings/profiles/"))).toBe("/settings/profiles");
  });

  it("keeps a history permalink on the sandbox detail route only", () => {
    const detail = "/workspace/sandboxes/sandbox-2";
    const route = parseWorkspaceRoute(detail, "?history=agent%3A42");
    expect(route).toEqual({ kind: "sandbox", sandboxId: "sandbox-2", historyId: "agent:42" });
    expect(workspaceRoutePath(route)).toBe(`${detail}?history=agent%3A42`);
    expect(parseWorkspaceRoute(`${detail}/tabs/tab-3`, "?history=agent%3A42")).toEqual({
      kind: "terminal", sandboxId: "sandbox-2", terminalId: "tab-3",
    });
  });

  it.each([
    "/workspace/creating",
    "/settings/integrations/codex",
    "/workspace/sandboxes/",
    "/workspace/sandboxes/one/tabs/",
    "/workspace/sandboxes/one/tabs/tab/extra",
    "/workspace/sandboxes/%E0%A4",
    "/workspace/sandboxes/%2e%2e",
    "/workspace/sandboxes/one%2Ftwo",
    "/workspace/sandboxes/one%5Ctwo",
    "/workspace/sandboxes/one/tabs/%00",
    "//workspace/sandboxes/one",
    "https://pandbox.example/workspace/sandboxes/one",
  ])("falls back from %s", (path) => {
    expect(parseWorkspaceRoute(path)).toEqual({ kind: "workspace" });
  });

  it.each(["", ".", "..", "first/second", "first\\second", "first\u0000second"])(
    "rejects unsafe route IDs before building a path (%j)",
    (sandboxId) => {
      expect(() => workspaceRoutePath({ kind: "sandbox", sandboxId })).toThrow(RangeError);
      expect(() => workspaceRoutePath({ kind: "terminal", sandboxId: "sandbox", terminalId: sandboxId })).toThrow(RangeError);
    },
  );
});

describe("workspace history entries", () => {
  const first = createWorkspaceHistoryEntry("first");
  const second = createWorkspaceHistoryEntry("second", first);
  const third = createWorkspaceHistoryEntry("third", second);

  it("round-trips indexed entries and computes offsets in both directions", () => {
    expect(readWorkspaceHistoryEntry(workspaceHistoryState(third))).toEqual({ chain: "first", index: 2, key: "third" });
    expect(workspaceHistoryOffset(first, third)).toBe(2);
    expect(workspaceHistoryOffset(third, first)).toBe(-2);
  });

  it("distinguishes entries that reuse an index after branching", () => {
    const replacement = createWorkspaceHistoryEntry("replacement", first);
    expect(replacement.index).toBe(second.index);
    expect(replacement.key).not.toBe(second.key);
    expect(workspaceHistoryOffset(second, replacement)).toBeNull();
  });

  it("uses no compensating offset for unknown, unrelated or identical entries", () => {
    expect(workspaceHistoryOffset(first, null)).toBeNull();
    expect(workspaceHistoryOffset(first, createWorkspaceHistoryEntry("other"))).toBeNull();
    expect(workspaceHistoryOffset(first, first)).toBeNull();
    expect(readWorkspaceHistoryEntry({ index: 1, chain: "first", key: "second" })).toBeNull();
    expect(readWorkspaceHistoryEntry(null)).toBeNull();
    expect(readWorkspaceHistoryEntry(workspaceHistoryState({ ...second, index: -1 }))).toBeNull();
    expect(readWorkspaceHistoryEntry(workspaceHistoryState({ ...second, index: 0.5 }))).toBeNull();
  });
});
