// @vitest-environment jsdom
import { afterEach, expect, it, vi } from "vitest";
import type { Session } from "./api";
import type { WorkspaceRoute } from "./workspaceNavigation";

const feed = vi.hoisted(() => ({ started: [] as string[] }));
vi.mock("./connectionDiagnostics", () => ({ feedOpenEpoch: () => 1, reportFeedOpen: () => undefined }));
vi.mock("./features/conversationHistory/feedOpenTiming", async importOriginal => ({
  ...await importOriginal<typeof import("./features/conversationHistory/feedOpenTiming")>(),
  startFeedOpen: (sandbox: string) => { feed.started.push(sandbox); },
}));
const { openFromResources, openFromSidebar } = await import("./sandboxOpening");

const headless = { id: "sandbox-a", launch_mode: "headless" } as Session;
const settings: WorkspaceRoute = { kind: "settings", section: "statistics" };

afterEach(() => { feed.started = []; });

it("measures a sidebar opening of a feed once the router accepts it", () => {
  const open = vi.fn(() => true);
  expect(openFromSidebar(open, headless, settings)).toBe(true);
  expect(open).toHaveBeenCalledWith(headless);
  expect(feed.started).toEqual(["sandbox-a"]);
});

it("does not measure a sidebar opening the router refuses", () => {
  expect(openFromSidebar(() => false, headless, settings)).toBe(false);
  expect(feed.started).toEqual([]);
});

it("never measures Open sandbox in Resources and focuses the main area only after accepted navigation", () => {
  const focusMain = vi.fn();
  expect(openFromResources(() => false, headless, focusMain)).toBe(false);
  expect(focusMain).not.toHaveBeenCalled();
  const open = vi.fn(() => true);
  expect(openFromResources(open, headless, focusMain)).toBe(true);
  expect(open).toHaveBeenCalledWith(headless);
  expect(focusMain).toHaveBeenCalledTimes(1);
  expect(feed.started).toEqual([]);
});
