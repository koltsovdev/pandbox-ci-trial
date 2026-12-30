// @vitest-environment jsdom
import "@testing-library/jest-dom/vitest";
import "./App.test.fixtures";
import { MantineProvider } from "@mantine/core";
import { act, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { StrictMode, Suspense, type ReactNode } from "react";
import { expect, it, vi } from "vitest";
import { App } from "./App";
import { AboutSandbox } from "./features/about-sandbox/AboutSandbox";
import { lazySection, SectionRecovery } from "./lazySection";
import { createDrafts } from "./features/questions/questionsContext";
import { ConversationOutbox } from "./features/conversationHistory/outbox";
import type { VoiceSnapshot } from "./features/voice/voiceTypes";
import { authenticatedFetch, jsonResponse, terminal } from "./App.test.fixtures";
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
  id: "sandbox-1", status: "ready", launch_mode: "headless", session_integration: "api", title: "Release check", display_title: "Release check",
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

it("protects a rename started while the terminal is loading", async () => {
  let failImport!: () => void;
  vi.doMock("./Terminal", () => new Promise<never>((_, reject) => {
    failImport = () => reject(new TypeError("Module unavailable"));
  }));
  const confirm = vi.spyOn(window, "confirm").mockReturnValue(false);
  vi.spyOn(document, "visibilityState", "get").mockReturnValue("visible");
  vi.stubGlobal("fetch", authenticatedFetch(async path => path === "/" ? jsonResponse({}) : undefined,
    [terminal("tab-a", "Build")]));
  sessionStorage.clear();
  window.history.replaceState(null, "", "/workspace/sandboxes/sandbox-1/tabs/tab-a");
  try {
    render(<App />);
    fireEvent.click(await screen.findByRole("button", { name: "Build" }));
    fireEvent.click(screen.getByRole("menuitem", { name: "Rename session" }));
    fireEvent.change(screen.getByLabelText("Session name"), { target: { value: "Release build" } });
    await waitFor(() => expect(failImport).toBeDefined());
    await act(async () => failImport());
    const reload = await screen.findByRole("button", { name: "Reload" });
    // An automatic reload must first mark the section in this tab.
    expect(sessionStorage.getItem("pandbox:section-reload:Terminal")).toBeNull();
    expect(confirm).not.toHaveBeenCalled();
    fireEvent.click(reload);
    expect(confirm).toHaveBeenCalledWith("Reload and discard unsaved changes?");
    expect(screen.getByLabelText("Session name")).toHaveValue("Release build");
  } finally {
    vi.doUnmock("./Terminal");
  }
});

function sectionFixture() {
  const outbox = new ConversationOutbox("other-chat", "sandbox");
  const drafts = createDrafts();
  const snapshot: VoiceSnapshot = { phase: "idle", startedAt: 0, maxMs: 300_000, message: "", notice: "", results: [], controls: 0, hasDraft: false };
  const listeners = new Set<() => void>();
  const workspace = {
    voice: {
      getSnapshot: () => snapshot,
      subscribe: (listener: () => void) => { listeners.add(listener); return () => { listeners.delete(listener); }; },
    },
    outboxes: new Map([["other-chat", outbox]]),
    hasDraft: drafts.hasDraft, blocked: false, reload: vi.fn(),
  };
  const probe = vi.fn().mockResolvedValue({ ok: true });
  vi.stubGlobal("fetch", probe);
  vi.spyOn(document, "visibilityState", "get").mockReturnValue("visible");
  vi.spyOn(navigator, "onLine", "get").mockReturnValue(true);
  const load = vi.fn<() => Promise<() => ReactNode>>().mockRejectedValue(new TypeError("Module unavailable"));
  const loaded = () => <p>Section ready</p>;
  sessionStorage.clear();
  // A new module instance simulates navigation in the same browser tab.
  async function open(Section = lazySection("ResourcesTab", load)) {
    let view: ReturnType<typeof render>;
    await act(async () => {
      view = render(<StrictMode><SectionRecovery.Provider value={workspace}>
        <Suspense fallback="Loading"><Section /></Suspense>
      </SectionRecovery.Provider></StrictMode>);
    });
    return view!.unmount;
  }
  return { open, outbox, drafts, snapshot, probe, load, loaded, reload: workspace.reload,
    notify: () => act(() => { for (const listener of listeners) listener(); }) };
}

it("keeps About sandbox readings visible without probing or reloading when the chart import fails", async () => {
  const { open, probe, reload } = sectionFixture();
  probe.mockImplementation(authenticatedFetch(async path => path === `/v1/sessions/${room.id}` ? jsonResponse({ session: room }) : undefined));
  const loadChart = vi.fn(() => { throw new TypeError("Chart module unavailable"); });
  vi.doMock("./features/statistics/StatisticsChart", loadChart);
  try {
    await open(() => <MantineProvider env="test">
      <AboutSandbox sandbox={room as Session} onClose={() => {}} />
    </MantineProvider>);
    const dialog = within(screen.getByRole("dialog"));
    await dialog.findAllByText("Chart unavailable");
    for (const [label, reading] of [["CPU now", "0.25 vCPU"], ["Memory now", "1.0 GiB"], ["Sandbox disk", "1.0 GiB"]]) {
      const row = within(dialog.getByText(label, { selector: "dt" }).nextElementSibling as HTMLElement);
      expect(row.getByText(reading)).toBeVisible();
      expect(row.getByText("Chart unavailable")).toBeVisible();
    }
    expect(loadChart).toHaveBeenCalledOnce();
    expect(probe.mock.calls.some(([, init]) => init?.method === "HEAD")).toBe(false);
    expect(reload).not.toHaveBeenCalled();
  } finally {
    vi.doUnmock("./features/statistics/StatisticsChart");
  }
});

it("keeps optional content local on import failure and retries when reopened", async () => {
  const { open, load, loaded, reload, probe } = sectionFixture();
  const Section = lazySection("Optional", load, () => <p>Chart unavailable</p>);
  const close = await open(Section);
  expect(screen.getByText("Chart unavailable")).toBeVisible();
  expect(probe).not.toHaveBeenCalled();
  expect(reload).not.toHaveBeenCalled();
  expect(load).toHaveBeenCalledTimes(1);
  close();
  load.mockResolvedValueOnce(loaded);
  await open(Section);
  expect(screen.getByText("Section ready")).toBeVisible();
});

it("reloads the current address only once per failing section until a successful import", async () => {
  const { open, load, loaded, reload } = sectionFixture();
  const confirm = vi.spyOn(window, "confirm");
  window.history.replaceState(null, "", "/settings/statistics?view=cpu#history");
  const unmount = await open();
  expect(reload).toHaveBeenCalledTimes(1);
  expect(window.location.href).toMatch(/\/settings\/statistics\?view=cpu#history$/);
  unmount();
  const close = await open();
  expect(reload).toHaveBeenCalledTimes(1);
  expect(screen.getByRole("status")).toHaveTextContent("Pandbox may have been updated. Reload the page to open this section.");
  fireEvent.click(screen.getByRole("button", { name: "Reload" }));
  expect(reload).toHaveBeenCalledTimes(2);
  expect(confirm).not.toHaveBeenCalled();
  close();
  load.mockResolvedValueOnce(loaded);
  const leave = await open();
  expect(screen.getByText("Section ready")).toBeVisible();
  leave();
  await open();
  expect(reload).toHaveBeenCalledTimes(3);
});

it.each(["message", "attachment", "answer", "choice"])("protects an unsent %s in another section", async kind => {
  const { open, outbox, drafts, reload } = sectionFixture();
  const confirm = vi.spyOn(window, "confirm").mockReturnValueOnce(false).mockReturnValueOnce(true);
  if (kind === "message") outbox.edit("Keep this message");
  if (kind === "attachment") outbox.attach([new File(["data"], "notes.txt")]);
  if (kind === "answer") drafts.set("question", { text: "Keep this answer", choice: 0 });
  if (kind === "choice") drafts.set("question", { text: "", choice: 1 });
  await open();
  expect(reload).not.toHaveBeenCalled();
  expect(confirm).not.toHaveBeenCalled();
  const button = screen.getByRole("button", { name: "Reload" });
  fireEvent.click(button);
  expect(confirm).toHaveBeenCalledWith("Reload and discard unsaved changes?");
  expect(reload).not.toHaveBeenCalled();
  fireEvent.click(button);
  expect(reload).toHaveBeenCalledOnce();
});

it("keeps the microphone and transcription alive without a deferred reload", async () => {
  const { open, snapshot, notify, reload } = sectionFixture();
  snapshot.phase = "recording";
  await open();
  const button = screen.getByRole("button", { name: "Reload" });
  expect(button).toBeDisabled();
  expect(screen.getByRole("status")).toHaveTextContent("Finish voice input before reloading.");
  fireEvent.click(button);
  snapshot.phase = "transcribing";
  notify();
  expect(button).toBeDisabled();
  snapshot.phase = "idle";
  notify();
  expect(button).toBeEnabled();
  expect(reload).not.toHaveBeenCalled();
  fireEvent.click(button);
  expect(reload).toHaveBeenCalledOnce();
});

it.each(["offline", "unreachable"])("retries an %s section in place after reconnecting", async kind => {
  const { open, probe, load, loaded, reload } = sectionFixture();
  const online = vi.spyOn(navigator, "onLine", "get").mockReturnValue(kind !== "offline");
  probe.mockRejectedValue(new TypeError("Network error"));
  await open();
  expect(probe).toHaveBeenCalledTimes(kind === "offline" ? 0 : 1);
  expect(screen.getByRole("status")).toHaveTextContent(kind === "offline"
    ? "You’re offline. Reconnect and try again."
    : "Pandbox is unreachable. Try again in a moment.");
  online.mockReturnValue(true);
  load.mockResolvedValueOnce(loaded);
  await act(async () => fireEvent.click(screen.getByRole("button", { name: "Try again" })));
  expect(screen.getByText("Section ready")).toBeVisible();
  expect(reload).not.toHaveBeenCalled();
});

it.each(["hidden", "storage blocked"])("does not reload automatically when the tab is %s", async kind => {
  const { open, reload } = sectionFixture();
  if (kind === "hidden") vi.spyOn(document, "visibilityState", "get").mockReturnValue("hidden");
  else vi.spyOn(Storage.prototype, "setItem").mockImplementation(() => { throw new Error("Blocked"); });
  await open();
  expect(reload).not.toHaveBeenCalled();
  expect(screen.getByRole("button", { name: "Reload" })).toBeEnabled();
});
