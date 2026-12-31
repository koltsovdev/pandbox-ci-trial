// @vitest-environment jsdom
import "@testing-library/jest-dom/vitest";
import "./App.test.fixtures";
import { authenticatedFetch, emitWorkspaceProjection, findButtonByText, jsonResponse, terminal } from "./App.test.fixtures";
import { act, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { beforeEach, expect, it, vi } from "vitest";
import { App } from "./App";
import type { Session } from "./api";
import { openAs } from "./features/new-sandbox/wizard.test-utils";

const identity = (name: string) => ({ name, color_key: "g01", palette_version: 1, background: "#d60000", foreground: "#fff" });
const sandbox = (id: string, name: string, more: Partial<Session> = {}): Session => ({
  id, display_title: `Work in ${name}`, display_identity: identity(name), repository_path: `atlas/${name}`,
  status: "ready", ready_for_work: true, capabilities: [], created_at: "2026-12-30T10:00:00Z", asks_questions: true, ...more,
});
const accepted = { status: "checking_close", ready_for_work: false, deletion_phase: "inspect_close", operation_id: "delete-1", deletion_requested_at: "2026-12-30T11:00:00Z" };
const report = { clean: false, active_terminal: false, active_executions: 0, modified_files: ["src/a.ts", "src/b.ts"], untracked_files: [], ignored_files: [],
  local_commits: [], stashes: [], ahead_by: 0, has_upstream: true, active_file_writes: 0 };
const page = { dubai: "/workspace/sandboxes/dubai", oslo: "/workspace/sandboxes/oslo" };

let sessions: Session[];
let removed: Set<string>;
let respond: () => Promise<unknown> | unknown;
let create: () => Promise<unknown> | undefined;
beforeEach(() => {
  sessions = [sandbox("dubai", "dubai"), sandbox("oslo", "oslo")];
  removed = new Set();
  create = () => undefined;
  tabs = [];
  respond = () => {
    sessions = sessions.map(item => item.id === "dubai" ? { ...item, ...accepted } : item);
    return jsonResponse({ session: sessions[0] }, 202);
  };
});

const lastTab = { ...terminal("last", "Last tab"), session_id: "dubai" };
let tabs: typeof lastTab[] = [];

async function open(path = page.dubai, action = () => findButtonByText("Delete sandbox")) {
  window.history.replaceState(null, "", path);
  vi.stubGlobal("fetch", authenticatedFetch(async (url, init) => {
    if (url === "/v1/questions") return jsonResponse({ open: [], closed: [], pending: [], merges: [] });
    if (url === "/v1/sessions" && init?.method === "POST") return create();
    if (url === "/v1/sessions") return jsonResponse({ sessions });
    if (url.endsWith("/close-check")) return jsonResponse({ close_check: report });
    if (url.startsWith("/v1/terminals/") && init?.method === "DELETE") return jsonResponse({
      terminal: { ...lastTab, state: "ended", closed_at: "2026-12-30T11:00:00Z" },
      close: { operation_id: "close", session_id: "dubai", state: "question", question: "Delete the sandbox?", answers: ["delete", "keep"], inspection_unavailable: true },
    });
    if (init?.method === "DELETE") return respond();
    if (url.startsWith("/v1/sessions/dubai/terminals")) return jsonResponse({ terminals: tabs });
    const id = /^\/v1\/sessions\/([^/?]+)$/.exec(url)?.[1];
    if (id && removed.has(id)) return jsonResponse({ error: { code: "not_found", message: "Not found" } }, 404);
  }));
  render(<App />);
  return action();
}
const publish = () => act(async () => { emitWorkspaceProjection({ sessions }); });
const remove = async (id: string) => {
  removed.add(id);
  sessions = sessions.filter(item => item.id !== id);
  await act(async () => { emitWorkspaceProjection({ sessions, removedSessionIDs: [id] }); });
};
async function confirm() {
  fireEvent.click(await findButtonByText("Delete sandbox"));
  const dialog = await screen.findByRole("dialog", { name: "Delete sandbox dubai?" });
  await act(async () => { fireEvent.click(within(dialog).getByRole("button", { name: "Delete sandbox" })); });
}

it("names the sandbox and its repository, then replaces its page with Questions", async () => {
  await open();
  const entries = window.history.length;
  fireEvent.click(await findButtonByText("Delete sandbox"));
  const dialog = await screen.findByRole("dialog", { name: "Delete sandbox dubai?" });
  expect(within(dialog).getByRole("list", { name: "atlas/dubai · Files and folders: 2" })).toBeVisible();
  fireEvent.click(within(dialog).getByRole("button", { name: "Keep sandbox" }));
  expect(window.location.pathname).toBe(page.dubai);
  await confirm();
  await waitFor(() => expect(window.location.pathname).toBe("/questions"));
  expect(window.history.length).toBe(entries);
  expect(await screen.findByText("All decided")).toBeVisible();
  await remove("dubai");
  expect(screen.queryByText(/was deleted|wasn’t deleted/)).toBeNull();
});

it("reports an accepted deletion that failed until its page is shown", async () => {
  await open();
  await confirm();
  await waitFor(() => expect(window.location.pathname).toBe("/questions"));
  await publish();
  expect(screen.queryByText("Sandbox dubai wasn’t deleted")).toBeNull();
  sessions = [sandbox("dubai", "dubai", { operation_id: "delete-1" }), sessions[1]];
  await publish();
  expect(await screen.findByText("Sandbox dubai wasn’t deleted")).toBeVisible();
  fireEvent.click(screen.getByRole("button", { name: "Show" }));
  await waitFor(() => expect(window.location.pathname).toBe(page.dubai));
  await act(async () => { fireEvent.click(await screen.findByRole("button", { name: /Questions/ })); });
  expect(await screen.findByText("All decided")).toBeVisible();
  expect(screen.queryByText("Sandbox dubai wasn’t deleted")).toBeNull();
});

it("does not move a user who left before the server answered", async () => {
  const accept = respond;
  let answer = () => {};
  respond = () => new Promise(done => { answer = () => done(accept()); });
  await open();
  await confirm();
  await act(async () => { window.history.pushState(null, "", page.oslo); window.dispatchEvent(new PopStateEvent("popstate")); });
  await act(async () => { answer(); });
  await publish();
  expect(window.location.pathname).toBe(page.oslo);
});

it("does not take a new session away when a late answer accepts the deletion", async () => {
  const accept = respond;
  let answer = () => {};
  let created = () => {};
  respond = () => new Promise(done => { answer = () => done(accept()); });
  create = () => new Promise(done => { created = () => done(jsonResponse({ session: sandbox("lima", "lima", { status: "provisioning", ready_for_work: false }) }, 201)); });
  await open();
  await confirm();
  fireEvent.click(await screen.findByRole("button", { name: /New session/ }));
  const dialog = await screen.findByRole("dialog", { name: "New sandbox" });
  openAs("Shell only");
  await act(async () => { fireEvent.click(within(dialog).getByRole("button", { name: "Create sandbox" })); });
  await act(async () => { answer(); });
  expect(window.location.pathname).not.toBe("/questions");
  await act(async () => { created(); });
  await waitFor(() => expect(window.location.pathname).toBe("/workspace/sandboxes/lima"));
});

it("closes the last-tab question when another device deletes its sandbox", async () => {
  tabs = [lastTab];
  vi.stubGlobal("confirm", () => true);
  fireEvent.click(await open(`${page.dubai}/tabs/last`, () => screen.findByRole("button", { name: "Close tab" })));
  expect(await screen.findByRole("dialog", { name: "Delete sandbox dubai with its last tab?" })).toBeVisible();
  await remove("dubai");
  expect(await screen.findByText("Sandbox dubai was deleted")).toBeVisible();
  expect(screen.queryByRole("dialog")).toBeNull();
  expect(screen.getByRole("main")).not.toHaveAttribute("inert");
});

it("keeps the page when the server refuses the deletion", async () => {
  respond = () => jsonResponse({ error: { code: "conflict", message: "Busy" } }, 409);
  await open();
  await confirm();
  expect(window.location.pathname).toBe(page.dubai);
});

it("opens Questions with a short notice when another device deleted the open sandbox", async () => {
  await open();
  await remove("dubai");
  expect(await screen.findByText("Sandbox dubai was deleted")).toBeVisible();
  expect(window.location.pathname).toBe("/questions");
  await waitFor(() => expect(screen.queryByText("Sandbox dubai was deleted")).toBeNull(), { timeout: 4_000 });
});

it("says nothing about a deleted sandbox that was not open", async () => {
  await open(page.oslo);
  await remove("dubai");
  expect(window.location.pathname).toBe(page.oslo);
});

it("opens another sandbox, without a notice, after the server cleans up a failed creation", async () => {
  sessions[0] = sandbox("dubai", "dubai", { status: "failed", ready_for_work: false });
  await open();
  await remove("dubai");
  await waitFor(() => expect(window.location.pathname).toBe(page.oslo));
  expect(screen.queryByText(/was deleted/)).toBeNull();
});

it("keeps the page, and says there why the deletion failed, when no other sandbox can ask", async () => {
  sessions[1] = sandbox("oslo", "oslo", { asks_questions: false });
  await open();
  await confirm();
  await publish();
  expect(await screen.findByRole("heading", { name: "Deleting sandbox" })).toBeVisible();
  expect(window.location.pathname).toBe(page.dubai);
  sessions = [sandbox("dubai", "dubai", { ...accepted, deletion_error: "cleanup_failed" }), sessions[1]];
  await publish();
  expect(await screen.findByRole("heading", { name: "Deletion blocked" })).toBeVisible();
  expect(screen.getByText("Reason: cleanup_failed")).toBeVisible();
  expect(window.location.pathname).toBe(page.dubai);
  await remove("dubai");
  await waitFor(() => expect(window.location.pathname).toBe(page.oslo));
});

it.each([[409, "sandbox_already_ready"], [500, "internal"]])("tells about a later deletion after a creation was not canceled (%i)", async (status, code) => {
  sessions[0] = sandbox("dubai", "dubai", { launch_mode: "headless", status: "provisioning", ready_for_work: false });
  respond = () => jsonResponse({ error: { code, message: "Not canceled" } }, status);
  await open(page.dubai, () => screen.findByRole("button", { name: "Cancel" }));
  await act(async () => { fireEvent.click(screen.getByRole("button", { name: "Cancel" })); });
  sessions = [sandbox("dubai", "dubai", { launch_mode: "headless" }), sessions[1]];
  await publish();
  await remove("dubai");
  expect(await screen.findByText("Sandbox dubai was deleted")).toBeVisible();
});
