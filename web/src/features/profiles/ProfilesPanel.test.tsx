// @vitest-environment jsdom
import "@testing-library/jest-dom/vitest";
import { act, cleanup, fireEvent, render, renderHook, screen, waitFor, within } from "@testing-library/react";
import { MantineProvider } from "@mantine/core";
import { useEffect, useLayoutEffect, useState } from "react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { api, type EnvironmentProfile, type PreparationQueue } from "../../api";
import { ProfilesPanel } from "./ProfilesPanel";
import { NewSandboxDialog } from "../new-sandbox/NewSandboxDialog";
import { acceptProfileStream, subscribeProfiles } from "../new-sandbox/profileSource";
import { useEnvironmentProfiles } from "../new-sandbox/useEnvironmentProfiles";
import { openAs, options, pick, setting } from "../new-sandbox/wizard.test-utils";

const resolution = { workspace_image: "image", environment_fingerprint: "environment", tools: [], services: [] };
const ready: EnvironmentProfile = { id: "default", name: "Default", revision: 1, status: "ready", definition: { tools: [], services: [] }, ready: resolution, desired: resolution };
const queued: EnvironmentProfile = { ...ready, id: "queued", name: "Queued profile", status: "preparing", preparation: {
  identity: "job", profile_revision: 1, artifact_generation: 1, progress_revision: 1, state: "queued", stage: "queued", attempt: 0, max_attempts: 3, infrastructure_retries: 0,
  can_retry: false, observed_at: new Date().toISOString(), stage_started_at: "2026-01-01T00:00:00Z", percentage: null,
} };
const queue = (): PreparationQueue => ({ configured_concurrency: 2, effective_concurrency: 2, configured_revision: 1, effective_revision: 1, active_count: 2, available_count: 0, queued_count: 3, worker_state: "ready", observed_at: new Date().toISOString(), revision: 1 });
vi.mock("../auth/AuthGate", () => ({ useAuthControls: () => ({ requestFresh: vi.fn() }) }));
beforeEach(() => {
 vi.spyOn(api,"apiConnections").mockResolvedValue({api_connections:[]});
  vi.stubGlobal("matchMedia", vi.fn().mockReturnValue({ matches: false, addEventListener: vi.fn(), removeEventListener: vi.fn() }));
  vi.spyOn(api, "environmentProfiles").mockResolvedValue({ profiles: [ready, queued], server_time: new Date().toISOString() });
  vi.spyOn(api, "preparationQueue").mockResolvedValue(queue());
  vi.spyOn(api, "recentRepositories").mockResolvedValue({ repositories: [] });
});
afterEach(() => { acceptProfileStream({ live: false }); cleanup(); vi.restoreAllMocks(); vi.unstubAllGlobals(); });

it("shows the current build and a shared profile rank until the queue goes stale", async () => {
  const desired = { ...resolution, workspace_build_key: "shared" };
  const profile = { ...queued, desired, preparation: { ...queued.preparation!, desired_fingerprint: desired.environment_fingerprint } };
  const sibling = { ...profile, id: "sibling", name: "Shared profile" };
  const profiles = [ready, profile, sibling];
  vi.mocked(api.environmentProfiles).mockResolvedValue({ profiles, server_time: new Date().toISOString() });
  const status: PreparationQueue = { ...queue(), active_count: 1, queued_count: 3, configured_revision: 7, effective_revision: 7,
    queue: { omitted: 0, items: [
      { build_key: "active", kind: "tool", component: "codex", version: "0.160.0", state: "active", stage: "materializing", started_at: new Date(Date.now() - 62000).toISOString() },
      { build_key: "first", kind: "tool", component: "gitlab-cli", version: "1.120.0", state: "queued", position: 1 },
      { build_key: "shared", kind: "workspace_environment", state: "queued", position: 2 },
      { build_key: "a".repeat(64), kind: "workspace_environment", state: "queued", position: 3 },
    ] } };
  vi.mocked(api.preparationQueue).mockResolvedValue(status);
  render(<MantineProvider><ProfilesPanel /></MantineProvider>);
  const defaultRow = await screen.findByRole("article", { name: "Default" });
  const disclosure = within(defaultRow).getByRole("button", { name: "Default" });
  expect(disclosure).toHaveAccessibleDescription("Ready");
  expect(disclosure).toHaveAttribute("aria-expanded", "false");
  fireEvent.click(disclosure);
  expect(within(defaultRow).getByRole("button", { name: "Edit" })).toBeEnabled();
  const row = screen.getByRole("article", { name: "Queued profile" });
  const queuedDisclosure = within(row).getByRole("button", { name: "Queued profile" });
  expect(queuedDisclosure).toHaveAccessibleDescription("Queued, 1 ahead Waiting for environment image");
  expect(within(row).getByRole("status")).toHaveTextContent(/^Queued, 1 ahead$/);
  expect(within(row).queryByRole("progressbar")).toBeNull();
  fireEvent.click(queuedDisclosure);
  expect(within(row).getByText("Waiting for environment image")).toBeVisible();
  expect(within(screen.getByRole("article", { name: sibling.name })).getByRole("status")).toHaveTextContent("Queued, 1 ahead");
  expect(screen.queryByRole("radiogroup", { name: "Concurrent builds" })).toBeNull();
  const summary = screen.getByRole("region", { name: "Preparation queue" });
  expect(within(summary).getByRole("status")).toHaveTextContent("Builder busy · Codex 0.160.0 · Loading image");
  expect(within(summary).getByText("Waiting: 1 tool version · 2 profile environments")).toBeVisible();
  expect(within(summary).getByText("Queued profile, Shared profile")).toBeVisible();
  expect(within(summary).getByText("Profile environment (aaaaaaaa)")).toBeVisible();
  act(() => acceptProfileStream({ live: true, preparation: {
    ...status, configured_revision: 6, configured_concurrency: 5,
    observed_at: new Date(Date.now() + 2).toISOString(), active_count: 0, available_count: 5,
  } }));
  expect(within(summary).getByRole("status")).toHaveTextContent("Builder busy");
  act(() => acceptProfileStream({ live: true, preparationHealthy: false }));
  expect(within(summary).getByRole("status")).toHaveTextContent("Builder unavailable · Checking preparation state");
  expect(screen.queryByText(/\d ahead/)).toBeNull();
  expect(screen.queryByText(/slots available/)).toBeNull();
});

it("uses singular truncated counts and shows a profile retry time once", async () => {
  const profile: EnvironmentProfile = { ...ready, preparation: {
    ...queued.preparation!, state: "retry_wait", source: "npm", desired_fingerprint: "new", next_attempt_at: "2026-11-28T00:25:00Z",
  } };
  vi.mocked(api.environmentProfiles).mockResolvedValue({ profiles: [profile], server_time: new Date().toISOString() });
  vi.mocked(api.preparationQueue).mockResolvedValue({ ...queue(), queued_count: 1, active_count: 0, queue: {
    omitted: 1, items: [{ build_key: "first", kind: "tool", state: "queued" }],
  } });
  render(<MantineProvider><ProfilesPanel /></MantineProvider>);
  const row = within(await screen.findByRole("article", { name: profile.name }));
  const summary = within(screen.getByRole("region", { name: "Preparation queue" }));
  expect(summary.getByText("Waiting: 1 job")).toBeVisible();
  expect(summary.getByText("1 more job outside this list")).toBeVisible();
  for (const expanded of [false, true]) {
    if (expanded) fireEvent.click(row.getByRole("button", { name: profile.name }));
    expect(row.getByText("Waiting for npm")).toBeVisible();
    expect(row.getByText("Next try at", { exact: false })).toBeVisible();
    expect(row.queryByText("Retry at", { exact: false })).toBeNull();
  }
});

it("orders profiles alphabetically across different server orders", async () => {
  const profiles = [["z", "Alpha 2"], ["x", "Beta"], ["b", "alpha 10"], ["a", "alpha 2"]]
    .map(([id, name]) => ({ ...ready, id, name }));
  vi.mocked(api.environmentProfiles).mockResolvedValue({ profiles, server_time: new Date().toISOString() });
  render(<MantineProvider><ProfilesPanel /></MantineProvider>);
  await screen.findByRole("article", { name: "Beta" });
  const order = () => screen.getAllByRole("article").map(article => article.getAttribute("aria-label"));
  expect(order()).toEqual(["alpha 2", "Alpha 2", "alpha 10", "Beta"]);
  act(() => acceptProfileStream({ live: true, profiles: [...profiles].reverse() }));
  expect(order()).toEqual(["alpha 2", "Alpha 2", "alpha 10", "Beta"]);
});

it("has one selected preparation line, no list detail or footer repeat, and switches selection immediately", async () => {
  render(<MantineProvider><NewSandboxDialog ownerID="owner" opened integrations={{ gitlab: false, codex_connection: {can_launch: false,  state: "not_connected" } }} onCancel={() => {}} onCreate={() => {}} /></MantineProvider>);
  await waitFor(() => expect(setting("Environment")).toHaveTextContent("Default"));
  openAs("Shell only");
  fireEvent.click(setting("Environment"));
  const [readyRow, queuedRow] = options();
  expect(within(readyRow).queryByText(/Ready|Not ready|Environment ready/)).toBeNull();
  // jsdom has no layout, so an open list never counts as visible here.
  expect(within(queuedRow).getByText("Queued profile")).toBeInTheDocument();
  expect(within(queuedRow).getByText("Not ready")).toBeInTheDocument();
  fireEvent.click(queuedRow);
  expect(await screen.findByText("Queued · 2/2 builders busy · 3 jobs waiting")).toBeVisible();
  expect(screen.getAllByText("Queued · 2/2 builders busy · 3 jobs waiting")).toHaveLength(1);
  const create = screen.getByRole("button", { name: "Create sandbox" });
  expect(create).toBeDisabled();
  expect(create).toHaveAccessibleDescription("Queued · 2/2 builders busy · 3 jobs waiting");
  expect(document.querySelector("[data-create-reason]")).toBeEmptyDOMElement();
  expect(screen.queryByText(/\d+s\b|Next check in/)).toBeNull();
  pick("Environment", "Default");
  await waitFor(() => expect(create).toBeEnabled());
  expect(screen.queryByText("Queued · 2/2 builders busy · 3 jobs waiting")).toBeNull();
});

// Picks a listed profile while React commits the first profile list, before that
// commit's passive effects run: the window in which a loaded CI host resumed the
// test above and its click was overridden by the earlier selection.
function ClickWhenProfilesCommit({ name }: { name: string }) {
  const [listed, setListed] = useState(false);
  useEffect(() => subscribeProfiles(event => { if (event.type === "profiles") setListed(true); }), []);
  useLayoutEffect(() => {
    if (listed) options().find(option => option.textContent!.startsWith(name))!.click();
  }, [listed, name]);
  return null;
}

it("keeps a profile chosen before the committed profile list publishes its selection", async () => {
  render(<MantineProvider><NewSandboxDialog ownerID="owner" opened integrations={{ gitlab: false, codex_connection: {can_launch: false,  state: "not_connected" } }} onCancel={() => {}} onCreate={() => {}} /><ClickWhenProfilesCommit name="Queued profile" /></MantineProvider>);
  fireEvent.click(setting("Environment"));
  await waitFor(() => expect(setting("Environment")).toHaveTextContent("Queued profile"));
  expect(screen.getByText("Queued · 2/2 builders busy · 3 jobs waiting")).toBeVisible();
});

it("shares reads across screens and preserves a newer mutation against a late fallback response", async () => {
  let poll!: () => void;
  const realInterval = window.setTimeout.bind(window);
  vi.spyOn(window, "setTimeout").mockImplementation(((callback: () => void, delay?: number) => {
    if (delay === 2500) { poll = callback; return 12345; }
    return realInterval(callback, delay);
  }) as typeof window.setTimeout);
  const first = renderHook(() => useEnvironmentProfiles(true, "default", () => {}));
  const second = renderHook(() => useEnvironmentProfiles(true, "queued", () => {}));
  await waitFor(() => expect(first.result.current.profiles).toHaveLength(2));
  expect(api.environmentProfiles).toHaveBeenCalledTimes(1);
  let finish!: (value: { profiles: EnvironmentProfile[]; server_time: string }) => void;
  vi.mocked(api.environmentProfiles).mockImplementationOnce(() => new Promise(resolve => { finish = resolve; }));
  await act(async () => { poll(); });
  const revised = { ...queued, name: "Changed", revision: 2 };
  vi.spyOn(api, "updateEnvironmentProfile").mockResolvedValue({ profile: revised });
  await act(async () => { await second.result.current.save(queued, revised.name, revised.definition); });
  await act(async () => { finish({ profiles: [ready, queued], server_time: new Date().toISOString() }); });
  expect(first.result.current.profiles.find(profile => profile.id === queued.id)?.name).toBe("Changed");
  act(() => acceptProfileStream({ live: true, profiles: [ready, revised], preparation: queue(), profilesObservedAt: new Date().toISOString() }));
  const reads = vi.mocked(api.environmentProfiles).mock.calls.length;
  await act(async () => { poll(); });
  expect(api.environmentProfiles).toHaveBeenCalledTimes(reads);
});

it("does not advertise idle slots from an unavailable stream snapshot", async () => {
  render(<MantineProvider><ProfilesPanel /></MantineProvider>);
  await screen.findByRole("article", { name: "Default" });
  act(() => acceptProfileStream({ live: true, preparationHealthy: false }));
  expect(screen.getAllByText("Builder unavailable · Checking preparation state").length).toBeGreaterThan(0);
  expect(screen.queryByText(/slots available/)).toBeNull();
});
