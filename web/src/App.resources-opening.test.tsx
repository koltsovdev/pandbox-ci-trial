// @vitest-environment jsdom
import "@testing-library/jest-dom/vitest";
import "./App.test.fixtures";
import { fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import type { ReactNode } from "react";
import { expect, it, vi } from "vitest";
import { App } from "./App";
import { authenticatedFetch, jsonResponse } from "./App.test.fixtures";
import type { Session } from "./api";
import type { Statistics } from "./features/statistics/types";

// Only the feed measurement is observed; opensFeed stays real, so the
// sidebar case below measures because the route and the session ask for it.
const feed = vi.hoisted(() => ({ startFeedOpen: vi.fn() }));
vi.mock("./features/conversationHistory/feedOpenTiming", async importOriginal => ({
  ...await importOriginal<typeof import("./features/conversationHistory/feedOpenTiming")>(),
  startFeedOpen: feed.startFeedOpen,
}));
// The App fixture's coordinator has no statistics stream: one reading stands in for it.
const reading = vi.hoisted(() => ({ latest: undefined as unknown }));
vi.mock("./features/statistics/useStatistics", () => ({
  useStatistics: () => ({ latest: reading.latest, history: undefined, storage: undefined, setStorage: () => undefined, readFailed: false, receivedAt: 0 }),
}));
// Without the charts, StatisticsCharts still renders the sandbox table it is given.
vi.mock("./features/statistics/StatisticsCharts", () => ({ StatisticsCharts: ({ children }: { children?: ReactNode }) => <>{children}</> }));
vi.mock("./HeadlessSandboxView", () => ({
  HeadlessSandboxView: ({ sandbox }: { sandbox: Session }) => <div data-testid="opened-sandbox">{sandbox.id}</div>,
}));

const room = {
  id: "sandbox-1", status: "ready", launch_mode: "headless", session_integration: "api", title: "Release check",
  ready_for_work: true, runtime_reachable: true, capabilities: [], tools: [], created_at: "2026-12-18T09:00:00Z",
  display_identity: { name: "Atlas", color_key: "g04", palette_version: 1, background: "#05acc6", foreground: "#111" },
};
const at = "2026-12-18T10:00:00Z";
const series = { state: "live" as const, last_good_at: at, cadence_seconds: 60, step_seconds: 60, points: [] };
reading.latest = {
  from: at, to: at, compute: series, filesystem: series, sandbox_disk: series,
  current_compute: { captured_at: at, cpu_percent: 10, cpus: 8, memory_bytes: 2 ** 30, memory_total_bytes: 16 * 2 ** 30, inventory_at: at },
  sandboxes: [{ id: room.id, compute: { vcpu: 0.25, memory_bytes: 2 ** 30, uptime_seconds: 60 }, disk: { bytes: 2 ** 30, unknown_objects: 0 } }],
  shared_disk: { bytes: 0, unknown_objects: 0 }, unknown_disk_objects: 0,
} satisfies Statistics;

it("opens a sandbox from the Resources table without a feed measurement, and from the sidebar with one", { timeout: 30_000 }, async () => {
  window.history.replaceState(null, "", "/settings/statistics");
  vi.stubGlobal("fetch", authenticatedFetch(async path => {
    if (path === "/v1/sessions") return jsonResponse({ sessions: [room] });
  }));
  render(<App />);

  // The App fixture's pool reads without a false error.
  // Resources is a lazy chunk; its first load may take a while under load.
  const loaded = { timeout: 10_000 };
  const resources = await screen.findByRole("region", { name: "Sandbox resources" }, loaded);
  await waitFor(() => expect(resources).toHaveTextContent("Shared limit active"), loaded);
  expect(resources).not.toHaveTextContent("Resource limits are unavailable");

  const table = await screen.findByRole("region", { name: "Sandbox usage" }, loaded);
  // The pool first, then Docker usage with its range, then the sandbox table.
  const docker = screen.getByRole("heading", { name: "Docker usage" });
  expect(resources.compareDocumentPosition(docker) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
  expect(docker.compareDocumentPosition(table) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
  fireEvent.click(await within(table).findByRole("button", { name: "Release check · Atlas" }, loaded));
  fireEvent.click(within(table).getByRole("button", { name: "Open sandbox" }));
  expect(await screen.findByTestId("opened-sandbox", {}, loaded)).toHaveTextContent(room.id);
  expect(window.location.pathname).toBe("/workspace/sandboxes/sandbox-1");
  expect(document.querySelector("main.workspace")).toContainElement(document.activeElement as HTMLElement);
  expect(feed.startFeedOpen).not.toHaveBeenCalled();

  // Back in Settings, the same sandbox from the sidebar is a measured feed opening.
  fireEvent.click(screen.getByRole("button", { name: /^Settings/ }));
  await waitFor(() => expect(window.location.pathname).toBe("/settings/account"), loaded);
  expect(screen.queryByTestId("opened-sandbox")).toBeNull();
  const sessions = screen.getByRole("navigation", { name: "Sessions" });
  fireEvent.click(within(sessions).getByRole("button", { name: /^API sandbox Atlas · Release check:/ }));
  expect(await screen.findByTestId("opened-sandbox", {}, loaded)).toHaveTextContent(room.id);
  expect(feed.startFeedOpen).toHaveBeenCalledTimes(1);
  expect(feed.startFeedOpen).toHaveBeenCalledWith(room.id, expect.any(Number));
});
