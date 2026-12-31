// @vitest-environment jsdom
import "@testing-library/jest-dom/vitest";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { MantineProvider } from "@mantine/core";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { api, type EnvironmentProfile, type Session } from "../../api";
import { DateTimeProvider } from "../../ui/DateTime";
import { SessionTitleMenu } from "../../ui/SessionTitleMenu";
import type { WorkspaceCoordinator } from "../../workspaceStream";
import { invalidateIdentity, setAccessPhase } from "../auth/authContext";
import type { Statistics } from "../statistics/types";
import { AboutSandboxActions, aboutSandbox, type SandboxAgent } from "./AboutSandbox";

const environment = {
  workspace_image: "image", environment_fingerprint: "fingerprint",
  tools: [{ id: "codex", version: "0.160.0" }, { id: "go", version: "1.26.2" }],
  services: [{ id: "mongo", version: "8.0.4", image: "mongo", mongo_mode: "replica_set" }],
};
const solo = {
  id: "sandbox-solo", launch_mode: "headless", title: "Release verification", display_title: "Release verification", status: "ready", ready_for_work: true, runtime_reachable: true, capabilities: [],
  display_identity: { name: "Atlas", color_key: "g04", palette_version: 1, background: "#05acc6", foreground: "#111" },
  created_at: "2026-12-08T21:40:00Z", profile_id: "orbit", profile_revision: 3, environment,
  services: [{ id: "mongo", version: "8.0.4", image: "mongo", connection: "mongodb://mongo", state: "ready" }],
  tools: [{ name: "codex", version: "0.160.0", full_access: false }],
  repository_path: "example/release-tools", repository_web_url: "https://gitlab.example/example/release-tools",
  checkout_branch: "main", checkout_commit: "3f9c2a1d0b8e7f6a5c4b3a291807f6e5d4c3b2a1",
  session_mode: "solo", session_integration: "telegram", agent_selection: { kind: "codex", model: "gpt-6.1-sol", effort: "high" },
} as Session;
const pair = { ...solo, id: "sandbox-pair", title: "Search index review", display_title: "Search index review", session_mode: "pair", session_integration: "api",
  tools: [{ name: "codex", version: "0.160.0", full_access: true }, { name: "claude", version: "2.1.300", full_access: false }] } as Session;
const pairAgents: SandboxAgent[] = [
  { role: "primary", kind: "codex", model: "gpt-6.1-sol", effort: "high" },
  { role: "peer", kind: "claude", model: "claude-opus-5-5", effort: "max" },
];
// `ready` is the environment new sandboxes get.
const profile = ({ revision = 3, name = "Orbit backend", ready, candidate }: {
  revision?: number; name?: string; ready?: Partial<typeof environment>; candidate?: EnvironmentProfile["candidate"];
} = {}) => ({ id: "orbit", name, revision, status: "ready", definition: { tools: [], services: [] },
  ...(ready ? { ready: { ...environment, ...ready } } : {}), ...(candidate ? { candidate } : {}) }) as EnvironmentProfile;
const notice = "Orbit backend has changed since this sandbox was created.";

function workspace(reading?: Partial<Statistics["sandboxes"][number]>) {
  return { subscribeStatistics: (_range: string, sandbox: string | undefined, receive: (update: { data: Statistics }) => void) => {
    receive({ data: { from: "2026-12-09T11:00:00Z", to: "2026-12-09T12:00:00Z", compute: { points: [], step_seconds: 30 },
      sandbox_disk: { points: [], step_seconds: 300 }, sandboxes: reading ? [{ id: sandbox!, ...reading }] : [] } as unknown as Statistics });
    return () => {};
  } } as unknown as WorkspaceCoordinator;
}

// The workspace stream's shape: no profile, recorded environment, tools or
// checkout. Only GET /v1/sessions/{id} returns the full record.
const streamed = (record: Session) => ({ ...record, profile_id: undefined, profile_revision: undefined, environment: undefined,
  services: undefined, tools: undefined, repository_web_url: undefined, checkout_branch: undefined, checkout_commit: undefined }) as Session;

const actions = { openProfile: vi.fn(), newSandboxWithProfile: vi.fn() };
async function open(record: Session, coordinator = workspace(), agents?: SandboxAgent[], read?: () => Promise<{ session: Session }>) {
  vi.spyOn(api, "session").mockImplementation(() => read ? read() : Promise.resolve({ session: record }));
  render(<MantineProvider><DateTimeProvider timeZone="UTC"><AboutSandboxActions.Provider value={actions}>
    <SessionTitleMenu id={record.id} title="Orbit" about={aboutSandbox(streamed(record), coordinator, agents)} />
  </AboutSandboxActions.Provider></DateTimeProvider></MantineProvider>);
  fireEvent.click(screen.getByRole("button", { name: "Orbit" }));
  fireEvent.click(screen.getByRole("menuitem", { name: "About sandbox" }));
  return screen.findByRole("dialog", { name: `${record.title} ${record.display_identity!.name}` });
}
// A row's value; rows from the record replace their skeletons once it arrives.
const value = (dialog: HTMLElement, label: string) => within(dialog).getByText(label, { selector: "dt" }).nextElementSibling as HTMLElement;
const expectRow = (dialog: HTMLElement, label: string, text: string | RegExp) =>
  waitFor(() => expect(value(dialog, label)).toHaveTextContent(text));

beforeEach(() => {
  invalidateIdentity(); setAccessPhase("ready");
  actions.openProfile.mockReset(); actions.newSandboxWithProfile.mockReset();
  vi.stubGlobal("matchMedia", vi.fn().mockReturnValue({ matches: false, addEventListener: vi.fn(), removeEventListener: vi.fn() }));
  vi.stubGlobal("ResizeObserver", class { observe() {} unobserve() {} disconnect() {} });
  vi.spyOn(api, "environmentProfiles").mockResolvedValue({ profiles: [profile({ ready: {} })], server_time: new Date().toISOString() });
  vi.spyOn(api, "preparationQueue").mockRejectedValue(new Error("not needed"));
  const efforts = [{ id: "high", label: "High" }, { id: "max", label: "Max" }];
  vi.spyOn(api, "agents").mockResolvedValue({ agents: {
    codex: { can_launch: true, reason: "", label: "Codex", models: [{ id: "gpt-6.1-sol", label: "GPT-6.1 Sol", supports_effort: true }], efforts },
    claude: { can_launch: true, reason: "", label: "Claude Code", models: [{ id: "claude-opus-5-5", label: "Opus 5.5", supports_effort: true }], efforts },
  } });
});
afterEach(() => { cleanup(); vi.unstubAllGlobals(); vi.restoreAllMocks(); });

it("shows a ready sandbox's status, recorded environment, agent, permission and checkout, and closes on Escape", async () => {
  const dialog = await open(solo);
  expect(within(dialog).getByText("Ready", { selector: "strong" })).toBeInTheDocument();
  expect(dialog.querySelector(".about-sandbox-meta")).toHaveTextContent(/^created (?:.+ ago|yesterday)/);
  await expectRow(dialog, "Profile", "Orbit backend");
  expect(within(dialog).queryByText(notice)).not.toBeInTheDocument();
  await expectRow(dialog, "Tools", "Codex0.160.0Go1.26.2");
  await expectRow(dialog, "Services", "MongoDB8.0.4Ready");
  expect(within(dialog).getByRole("heading", { name: "Single agent" })).toBeInTheDocument();
  await waitFor(async () => await expectRow(dialog, "Agent", "Codex · GPT-6.1 Sol · High effortStandard"));
  await expectRow(dialog, "Controlled from", "Telegram");
  expect(await within(value(dialog, "Repository")).findByRole("link", { name: "example/release-tools" }))
    .toHaveAttribute("href", "https://gitlab.example/example/release-tools");
  await expectRow(dialog, "Branch", "main · 3f9c2a1");
  fireEvent.keyDown(dialog, { key: "Escape" });
  await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());
});

it("says that an agent in a terminal asks for approval", async () => {
  const dialog = await open({ ...solo, launch_mode: "interactive", session_integration: undefined });
  await expectRow(dialog, "Agent", "Codex · GPT-6.1 Sol · High effortAsk for approval");
});

it("says whether the agent can ask the user, once it is known and only for a chat", async () => {
  await expectRow(await open({ ...solo, asks_questions: true }), "Ask you questions", "On");
  cleanup();
  await expectRow(await open(solo), "Ask you questions", "Off");
  for (const record of [{ ...solo, session_mode: undefined }, { ...solo, launch_mode: "interactive" }] as Session[]) {
    cleanup();
    expect(within(await open(record)).queryByText("Ask you questions")).not.toBeInTheDocument();
  }
});

it("explains an outdated profile and opens New sandbox with it, or the profile itself", async () => {
  vi.mocked(api.environmentProfiles).mockResolvedValue({ profiles: [profile({ ready: { environment_fingerprint: "fingerprint-2",
    tools: [{ id: "codex", version: "0.161.0" }, { id: "python", version: "3.15.0" }], services: [] } })], server_time: new Date().toISOString() });
  const dialog = await open(pair, workspace(), pairAgents);
  expect(await within(dialog).findByText(notice)).toBeInTheDocument();
  expect(within(within(dialog).getByRole("list", { name: "What changed" })).getAllByRole("listitem").map(item => item.textContent))
    .toEqual(["Codex 0.160.0 → 0.161.0", "+ Python 3.15.0", "− Go 1.26.2", "− MongoDB 8.0.4"]);
  expect(within(dialog).getByRole("heading", { name: "Agent pair" })).toBeInTheDocument();
  await waitFor(async () => await expectRow(dialog, "Primary", "Codex · GPT-6.1 Sol · High effortFull access"));
  await expectRow(dialog, "Peer", "Claude Code · Opus 5.5 · Max effortFull access");
  fireEvent.click(within(dialog).getByRole("button", { name: "New sandbox with the current profile" }));
  expect(actions.newSandboxWithProfile).toHaveBeenCalledWith("orbit");
  await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());

  cleanup();
  const again = await open(pair, workspace(), pairAgents);
  fireEvent.click(await within(again).findByRole("button", { name: "Orbit backend" }));
  expect(actions.openProfile).toHaveBeenCalledWith("orbit");
});

it.each([
  ["a rename-only edit", solo, profile({ revision: 5, name: "Orbit services", ready: {} })],
  ["a pending candidate", solo, profile({ revision: 6, ready: {}, candidate: {
    definition: { tools: [{ id: "go", selector: { kind: "latest" } }], services: [] }, state: "verifying" } })],
  ["a profile with no ready environment", solo, profile({ revision: 5 })],
  ["a sandbox with no recorded environment", { ...solo, environment: undefined } as Session, profile({ ready: { environment_fingerprint: "fingerprint-2" } })],
])("shows no changed notice for %s", async (_case, sandbox, current) => {
  vi.mocked(api.environmentProfiles).mockResolvedValue({ profiles: [current], server_time: new Date().toISOString() });
  const dialog = await open(sandbox);
  await expectRow(dialog, "Profile", current.name);
  expect(within(dialog).queryByText(/has changed since this sandbox was created/)).not.toBeInTheDocument();
});

it("reads the record once per open, offers Retry inside Environment when it fails, and stops the read on close", async () => {
  let attempt = 0;
  const dialog = await open(solo, workspace(), undefined, () => ++attempt === 1 ? Promise.reject(new Error("unavailable")) : Promise.resolve({ session: solo }));
  const failure = await within(dialog).findByRole("alert");
  expect(failure).toHaveTextContent("Couldn’t load the profile and components.");
  await expectRow(dialog, "Agent", "Permissions unavailable");
  await expectRow(dialog, "Branch", "Unavailable");
  expect(api.session).toHaveBeenCalledTimes(1);
  fireEvent.click(within(failure).getByRole("button", { name: "Retry" }));
  await expectRow(dialog, "Tools", "Codex0.160.0");
  expect(api.session).toHaveBeenCalledTimes(2);
  const [, signal] = vi.mocked(api.session).mock.calls[1];
  fireEvent.keyDown(dialog, { key: "Escape" });
  await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());
  expect(signal?.aborted).toBe(true);
});

it("shows this sandbox's disk, CPU in vCPU, memory and uptime, marks partial measurements, and names the time zone once", async () => {
  const dialog = await open(solo, workspace({ compute: { vcpu: 0.46, memory_bytes: 1.6 * 1024 ** 3, uptime_seconds: (2 * 24 + 3) * 3600,
    memory_coverage: { known: 1, expected: 2 } }, disk: { bytes: 3.4 * 1024 ** 3, unknown_objects: 2 } }));
  await expectRow(dialog, "Sandbox disk", /^3\.4 GiB · partial measurement/);
  await expectRow(dialog, "CPU now", /^0\.46 vCPU(?! ·)/);
  await expectRow(dialog, "Memory now", /^1\.6 GiB · partial measurement/);
  await expectRow(dialog, "Uptime", "2 d 3 h");
  for (const chart of ["Disk", "CPU", "RAM"]) expect(await within(dialog).findByRole("img", { name: new RegExp(`^${chart} over 1h`) })).toBeInTheDocument();
  expect(within(dialog).getAllByText("UTC")).toHaveLength(1);
});

it("waits for a preparing sandbox and leaves its resources out", async () => {
  const preparing = { ...solo, status: "provisioning", provisioning_phase: "prepare_repository", ready_for_work: false, runtime_reachable: false,
    checkout_commit: undefined } as Session;
  const dialog = await open(preparing, workspace());
  expect(within(dialog).getByText("Preparing", { selector: "strong" })).toBeInTheDocument();
  expect(within(dialog).getByText("Cloning the repository")).toBeInTheDocument();
  expect(within(dialog).getByText("Shown once the sandbox is running.")).toBeInTheDocument();
  await expectRow(dialog, "Branch", /^main$/);
});
