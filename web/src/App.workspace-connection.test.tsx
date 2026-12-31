// @vitest-environment jsdom
import "@testing-library/jest-dom/vitest";
import "./App.test.fixtures";
import { act, fireEvent, render, screen, within } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { App } from "./App";
import { authenticatedFetch, emitWorkspaceProjection, jsonResponse, terminal } from "./App.test.fixtures";
import type { WorkspaceConnectionState } from "./workspaceStream";

const interactive = { id: "sandbox-1", display_title: "Sandbox sandbox-", status: "ready", capabilities: [], tools: [], created_at: "2026-11-01T00:00:00Z" };
const headless = { ...interactive, id: "api", display_title: "Codex @ status", launch_mode: "headless", session_integration: "api", repository_path: "group/status", ready_for_work: true, runtime_reachable: true, active_executions: 1, conversation_activity: { working: true }, agent_selection: { kind: "codex", model: "model", effort: "high" } };
const agentTab = (id: string) => ({ ...terminal(id, id), launch_kind: "codex", agent: { kind: "codex", activity: "working", revision: 1, pending_input_count: 0 } });
const advance = async (milliseconds: number) => { await act(async () => { await vi.advanceTimersByTimeAsync(milliseconds); }); };
const connection = (state: WorkspaceConnectionState) => act(() => emitWorkspaceProjection({ state }));
afterEach(() => vi.useRealTimers());

async function renderWorkspace() {
  vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout", "setInterval", "clearInterval", "Date", "performance"] });
  vi.setSystemTime(new Date("2026-11-01T00:00:00Z"));
  vi.stubGlobal("fetch", authenticatedFetch(async path => {
    if (path === "/v1/sessions") return jsonResponse({ sessions: [headless, interactive] });
    if (path.includes("cursor=older")) return jsonResponse({ terminals: [agentTab("Paged tab")], terminal_limit: 8, next_cursor: "" });
    if (path.startsWith("/v1/sessions/sandbox-1/terminals")) return jsonResponse({ terminals: [agentTab("First tab")], terminal_limit: 8, next_cursor: "older" });
    if (path.startsWith("/v1/sessions/api/terminals")) return jsonResponse({ terminals: [] });
  }));
  render(<App />);
  await advance(100);
}

function publishSource(clock: "wall" | "monotonic") {
  act(() => emitWorkspaceProjection({
    state: "live", sourceHealth: { runtime: "healthy" },
    sourceObservedAt: { runtime: new Date().toISOString() },
    sourceFreshUntil: clock === "monotonic" ? { runtime: performance.now() + 2_000 } : {},
  }));
}

function expectActivity(title: string, label: string, kind: string) {
  const row = screen.getByRole("button", { name: `${title}: ${label}` });
  expect(within(row).getByRole("img", { name: label })).toHaveClass(kind);
}

it.each(["wall", "monotonic"] as const)("freezes %s runtime freshness across reconnect states and clears it on recovery", async clock => {
  await renderWorkspace();
  publishSource(clock);
  expectActivity("API sandbox · Codex @ status", "Working", "working");
  await advance(500);
  connection("backing_off");
  for (const state of ["connecting", "offline", "resynchronizing"] as const) {
    await advance(20_000);
    connection(state);
    expectActivity("API sandbox · Codex @ status", "Working", "unknown");
  }
  const announcement = screen.getByRole("status", { name: "Workspace connection" });
  expect(announcement).toHaveTextContent("Reconnecting…");
  expect(announcement.closest("main, aside, button")).toBeNull();
  connection("live");
  expectActivity("API sandbox · Codex @ status", "Status unavailable", "unknown");
  publishSource(clock);
  expectActivity("API sandbox · Codex @ status", "Working", "working");
  await advance(16_000);
  connection("backing_off");
  expectActivity("API sandbox · Codex @ status", "Status unavailable", "unknown");
});

it("greys a REST-paged tab during an outage and restores it on recovery", async () => {
  await renderWorkspace();
  fireEvent.click(screen.getByRole("button", { name: "Load more sessions" }));
  await advance(0);
  expectActivity("Paged tab", "Working", "working");
  connection("offline");
  expectActivity("Paged tab", "Working", "unknown");
  connection("resynchronizing");
  expectActivity("Paged tab", "Working", "unknown");
  connection("live");
  expectActivity("Paged tab", "Working", "working");
});
