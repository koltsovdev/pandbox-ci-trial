// @vitest-environment jsdom
import "@testing-library/jest-dom/vitest";
import { cleanup, fireEvent, render, screen, within } from "@testing-library/react";
import { MantineProvider } from "@mantine/core";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { api, type EnvironmentDefinition, type EnvironmentProfile, type PreparationQueue, type ServiceImageStatus } from "../../api";
import { acceptProfileStream } from "../new-sandbox/profileSource";
import { ProfilesPanel } from "./ProfilesPanel";
import { ProfilesQueue } from "./ProfilesQueue";
import { DateTimeProvider } from "../../ui/DateTime";
import { serviceActivityLabel } from "./serviceImages";

vi.mock("../auth/AuthGate", () => ({ useAuthControls: () => ({ requestFresh: vi.fn() }) }));
afterEach(() => { acceptProfileStream({ live: false }); cleanup(); vi.restoreAllMocks(); vi.unstubAllGlobals(); });

const mongo = (state: ServiceImageStatus["state"], extra: Partial<ServiceImageStatus> = {}): ServiceImageStatus =>
  ({ id: "mongo", version: "7.0.29", image: "docker.io/library/mongo@sha256:1", state, ...extra });
const queue = (images?: ServiceImageStatus[], workerState: PreparationQueue["worker_state"] = "ready"): PreparationQueue => ({
  configured_concurrency: 1, effective_concurrency: 1, configured_revision: 1, effective_revision: 1, active_count: 1, available_count: 0,
  queued_count: 2, worker_state: workerState, observed_at: new Date().toISOString(), revision: 1, service_images: images,
});

it("summarises service activity once per digest", () => {
  const redis = { id: "redis", version: "7.4.2", image: "docker.io/library/redis@sha256:2", state: "waiting_for_download" } as const;
  const postgres = { id: "postgres", version: "17.2", image: "docker.io/library/postgres@sha256:3", state: "blocked" } as const;
  const label = serviceActivityLabel([mongo("pulling"), mongo("pulling"), redis, redis, postgres, mongo("available", { image: "x" })]);
  expect(label).toBe("Service images · Downloading MongoDB 7.0.29 · 1 waiting for download · 1 blocked");
  expect(serviceActivityLabel([mongo("available")])).toBeNull();
  expect(serviceActivityLabel(undefined)).toBeNull();
});

it("adds one service line to the queue and keeps the builder slot counts", () => {
  const status: PreparationQueue = { ...queue([mongo("pulling")]), queue: { omitted: 0, items: [
    { build_key: "active", kind: "tool", component: "codex", version: "0.160.0", state: "active", stage: "building" },
    { build_key: "next", kind: "tool", component: "gitlab-cli", version: "1.120.0", state: "queued", position: 1 },
  ] } };
  const { rerender } = render(<MantineProvider><ProfilesQueue queue={status} profiles={[]} now={Date.now()} /></MantineProvider>);
  const section = screen.getByRole("region", { name: "Preparation queue" });
  expect(within(section).getByText("Service images · Downloading MongoDB 7.0.29")).toBeInTheDocument();
  const withService = [within(section).getByRole("status").textContent, within(section).getByText(/^Waiting:/).textContent];
  rerender(<MantineProvider><ProfilesQueue queue={{ ...status, service_images: undefined }} profiles={[]} now={Date.now()} /></MantineProvider>);
  expect(within(section).queryByText(/Service images/)).toBeNull();
  expect([within(section).getByRole("status").textContent, within(section).getByText(/^Waiting:/).textContent]).toEqual(withService);
  expect(withService[1]).toBe("Waiting: 1 tool version");
});

it("names a failed tool row Failed and keeps Paused for a blocked builder", () => {
  const status: PreparationQueue = { ...queue(undefined, "blocked"), reason: "Docker storage is full.", queue: { omitted: 0, items: [
    { build_key: "failed", kind: "tool", component: "go", version: "1.26.9", state: "blocked", stage: "failed" },
    { build_key: "held", kind: "tool", component: "gitlab-cli", version: "1.120.0", state: "blocked", stage: "queued" },
  ] } };
  render(<MantineProvider><ProfilesQueue queue={status} profiles={[]} now={Date.now()} /></MantineProvider>);
  const section = screen.getByRole("region", { name: "Preparation queue" });
  expect(within(section).getByText("Tool version · Failed")).toBeInTheDocument();
  expect(within(section).getByText("Tool version · Paused")).toBeInTheDocument();
});

beforeEach(() => {
  vi.spyOn(api, "apiConnections").mockResolvedValue({ api_connections: [] });
  vi.stubGlobal("matchMedia", vi.fn().mockReturnValue({ matches: false, addEventListener: vi.fn(), removeEventListener: vi.fn() }));
  vi.spyOn(api, "recentRepositories").mockResolvedValue({ repositories: [] });
});

// The list after a fresh deploy: nine Ready profiles, seven with MongoDB.
type Service = [id: EnvironmentDefinition["services"][number]["id"], version: string];
type Image = ServiceImageStatus;
const image = ([id, version]: Service, state: Image["state"], extra: Partial<Image> = {}): Image =>
  ({ id, version, image: `docker.io/library/${id}@sha256:${id}${version}`, state, ...extra });
function ready(id: string, name: string, images: Image[] = []): EnvironmentProfile {
  const services = images.map(({ id, version, image }) => ({ id, version, image }));
  const resolution = { workspace_image: "image", environment_fingerprint: id, valid_until: "2099-01-01T00:00:00Z", tools: [{ id: "codex", version: "0.160.0" }], services };
  return { id, name, revision: 1, status: "ready", ready: resolution, desired: resolution, service_images: images,
    definition: { tools: [{ id: "codex", selector: { kind: "latest" } }],
      services: images.map(({ id, version }) => ({ id: id as Service[0], selector: { kind: "exact", version } })) } };
}
const mongo730: Service = ["mongo", "7.0.30"];
const at = "2026-12-07T17:12:00Z";
const next = "2026-12-07T18:05:00Z"; // 10:05 Pacific
const quietMarks: (Image["last_start"])[] = [undefined, { outcome: "not_checked" }, { outcome: "started", at }];
function show(profiles: EnvironmentProfile[], status = queue([])) {
  vi.spyOn(api, "environmentProfiles").mockResolvedValue({ profiles, server_time: new Date().toISOString() });
  vi.spyOn(api, "preparationQueue").mockResolvedValue(status);
  render(<MantineProvider><DateTimeProvider timeZone="America/Los_Angeles"><ProfilesPanel /></DateTimeProvider></MantineProvider>);
}
const notices = (name: string) => within(screen.getByRole("article", { name })).queryByRole("list", { name: `${name}: services needing attention` });
async function expand(name: string) {
  const row = await screen.findByRole("article", { name });
  fireEvent.click(within(row).getByRole("button", { name }));
  return row;
}
// A focused native button turns Enter into a click unless keydown was cancelled.
function pressEnter(control: HTMLElement) {
  expect(control.tagName).toBe("BUTTON");
  control.focus();
  expect(control).toHaveFocus();
  if (fireEvent.keyDown(control, { key: "Enter", code: "Enter" })) fireEvent.click(control);
  fireEvent.keyUp(control, { key: "Enter", code: "Enter" });
}

it.each(["ready", "unavailable"] as const)("keeps seven Ready profiles with a service quiet in one list (builder %s)", async workerState => {
  const states: Image["state"][] = ["available", "available", "available", "unknown", "unknown", "unknown", "available"];
  const names = ["Backend", "Billing", "Data import", "Docs", "Frontend QA", "Orbit", "Python lab"];
  const profiles = [ready("default", "Default"), ready("cli", "CLI tools"),
    ...names.map((name, index) => ready(`p${index}`, name, [image(mongo730, states[index], { last_start: quietMarks[index % 3] })]))];
  show(profiles, queue([], workerState));
  await screen.findByRole("article", { name: "Python lab" });
  for (const profile of profiles) {
    expect(screen.getByRole("article", { name: profile.name })).toHaveAttribute("data-tone", "ready");
    expect(notices(profile.name)).toBeNull();
  }
  const list = screen.getByRole("article", { name: "Default" }).parentElement!;
  expect(list).not.toHaveTextContent(/MongoDB|not checked|Image available|builder|your sandbox/i);
  // Expanded, the component list names the service and nothing more is said about it.
  const row = await expand("Orbit");
  expect(within(row).getByRole("list", { name: "Environment components" })).toHaveTextContent("MongoDB");
  expect(within(row).queryByRole("list", { name: "Orbit: service images" })).toBeNull();
  expect(document.body).not.toHaveTextContent(/not checked/i);
});

it("names a download in the background only in the expanded row, in a neutral tone", async () => {
  const images = [image(["mongo", "7.0.30"], "pulling"), image(["redis", "7.4.5"], "waiting_for_download"),
    image(["postgres", "17.2"], "waiting", { reason_code: "service_registry_wait", reason: "The service image registry asked to wait before the next download.", next_attempt_at: next })];
  show([ready("orbit", "Orbit", images)], queue(images));
  expect(await screen.findByText("Service images · Downloading MongoDB 7.0.30 · 1 waiting for download · 1 waiting to retry")).toBeInTheDocument();
  expect(notices("Orbit")).toBeNull();
  expect(screen.getByRole("article", { name: "Orbit" })).not.toHaveTextContent(/MongoDB|Redis|PostgreSQL/);
  const row = await expand("Orbit");
  const list = within(row).getByRole("list", { name: "Orbit: service images" });
  const lines = within(list).getAllByRole("listitem").map(item => item.textContent);
  expect(lines[0]).toBe("MongoDB 7.0.30: downloading image");
  expect(lines[1]).toBe("Redis 7.4.5: waiting for another image download");
  expect(lines[2]).toMatch(/^PostgreSQL 17\.2: image download postponed until 10:05; the registry asked to wait$/);
  expect(list).toHaveClass("profile-service-images");
  expect(within(list).queryAllByRole("listitem").filter(item => item.hasAttribute("data-tone"))).toHaveLength(0);
});

it("gives the image's own problem one notice with its cause and action, and no profile-level Retry", async () => {
  show([ready("downloads", "Downloads", [
    image(["redis", "7.4.5"], "waiting", { reason_code: "service_registry_unavailable", reason: "The service image registry is unavailable.", next_attempt_at: next }),
    image(["mongo", "7.0.30"], "waiting", { reason_code: "service_image_inspection_failed", reason: "The Docker Engine could not be checked for this service image.", next_attempt_at: next }),
  ]), ready("platform", "Platform", [
    image(["mongo", "8.0.29"], "blocked", { reason_code: "image_platform_mismatch", reason: "The Docker Engine has this service image for another platform." }),
  ]), ready("private", "Private", [
    image(["postgres", "17.2"], "blocked", { reason_code: "registry_credentials_invalid", reason: "The configured Docker credentials cannot be used for the service image." }),
    image(["redis", "7.4.5"], "blocked", { reason_code: "registry_credentials_missing", reason: "The configured Docker credentials do not cover the service image registry." }),
  ]), ready("refused", "Refused", [
    image(["mongo", "8.0.29"], "blocked", { reason_code: "permission_denied", reason: "The Docker Engine refused the service image download." }),
    image(["redis", "7.4.5"], "blocked", { reason_code: "invalid_runtime_spec", reason: "The service image cannot be used on this installation." }),
  ])]);
  await screen.findByRole("article", { name: "Refused" });
  const [redis, mongo] = within(notices("Downloads")!).getAllByRole("listitem");
  expect(redis).toHaveTextContent(/^Redis 7\.4\.5: image download failed\. Retrying at 10:05\. You can still open a sandbox\.$/);
  expect(mongo).toHaveTextContent(/^MongoDB 7\.0\.30: image check failed\. Retrying at 10:05\. You can still open a sandbox\.$/);
  expect(mongo).not.toHaveTextContent(/download/);
  for (const item of [redis, mongo]) expect(item).toHaveAttribute("data-tone", "warning");
  const platform = within(notices("Platform")!).getByRole("listitem");
  expect(platform).toHaveTextContent("MongoDB 8.0.29: image cannot be used. The Docker Engine has this service image for another platform. Choose another version for new sandboxes.");
  expect(within(platform).getByRole("button", { name: "Edit profile" })).toBeInTheDocument();
  const [invalid, missing] = within(notices("Private")!).getAllByRole("listitem");
  expect(invalid).toHaveTextContent(/^PostgreSQL 17\.2: image download blocked\. The configured Docker credentials cannot be used for the service image\. This is fixed in the installation, not in the profile\.$/);
  expect(missing).toHaveTextContent(/^Redis 7\.4\.5: image download blocked\. The configured Docker credentials do not cover the service image registry\. This is fixed in the installation, not in the profile\.$/);
  // Any other block shows the builder's reason alone, with no remedy.
  const [refused, unusable] = within(notices("Refused")!).getAllByRole("listitem");
  expect(refused).toHaveTextContent(/^MongoDB 8\.0\.29: image download blocked\. The Docker Engine refused the service image download\.$/);
  expect(unusable).toHaveTextContent(/^Redis 7\.4\.5: image download blocked\. The service image cannot be used on this installation\.$/);
  for (const item of [invalid, missing, refused, unusable]) expect(within(item).queryByRole("button")).toBeNull();
  expect(within(notices("Downloads")!).queryByRole("button")).toBeNull();
  expect(screen.queryByRole("button", { name: /Retry/ })).toBeNull();
  // Expanded, the builder's own reason and the time are named.
  const row = await expand("Downloads");
  expect(within(within(row).getByRole("list", { name: "Downloads: service images" })).getAllByRole("listitem")[0])
    .toHaveTextContent(/^Redis 7\.4\.5: image download failed · The service image registry is unavailable\. · Next try at 10:05$/);
  for (const profile of ["Downloads", "Platform", "Private", "Refused"]) expect(screen.getByRole("article", { name: profile })).toHaveAttribute("data-tone", "ready");
});

it("puts a failed start first per service and opens the editor from its line by keyboard", async () => {
  const exited = { outcome: "failed", stage: "exited", reason_code: "service_exited", exit_code: 1, at } as const;
  show([ready("pinned", "Pinned", [
    image(["mongo", "8.0.29"], "waiting", { reason_code: "service_registry_unavailable", reason: "The service image registry is unavailable.", next_attempt_at: next, last_start: exited }),
    image(["redis", "7.4.5"], "waiting", { reason_code: "service_image_unavailable", reason: "The service image could not be downloaded.", next_attempt_at: next }),
  ]), ready("other", "Other", [image(mongo730, "available")])]);
  await screen.findByRole("article", { name: "Pinned" });
  const list = notices("Pinned")!;
  const items = within(list).getAllByRole("listitem");
  expect(items).toHaveLength(2);
  expect(items.filter(item => item.textContent?.includes("MongoDB"))).toHaveLength(1);
  const [mongo, redis] = items;
  expect(mongo).toHaveAttribute("data-tone", "failed");
  expect(mongo).toHaveTextContent(/^MongoDB 8\.0\.29 exited with code 1 in your sandbox on 2026-12-07 09:12\. Retry the service in that sandbox, or edit the profile to change the version for new sandboxes\.Edit profile$/);
  expect(mongo).not.toHaveTextContent(/image download failed/);
  expect(redis).toHaveAttribute("data-tone", "warning");
  expect(redis).toHaveTextContent(/^Redis 7\.4\.5: image download failed\. Retrying at 10:05\. You can still open a sandbox\.$/);
  const edit = within(mongo).getByRole("button", { name: "Edit profile" });
  expect(edit).toHaveAccessibleDescription(/^MongoDB 8\.0\.29 exited with code 1/);
  expect(edit).not.toHaveTextContent(/retry/i);
  expect(screen.getByRole("article", { name: "Pinned" })).toHaveAttribute("data-tone", "ready");
  pressEnter(edit);
  const dialog = await screen.findByRole("dialog", { name: "Edit profile" });
  expect(within(dialog).getByRole("textbox", { name: "Profile name" })).toHaveValue("Pinned");
});

it("keeps the image's problem in the expanded detail under a failed start", async () => {
  const exited = { outcome: "failed", stage: "exited", reason_code: "service_exited", exit_code: 1, at } as const;
  show([ready("pinned", "Pinned", [image(["mongo", "8.0.29"], "waiting",
    { reason_code: "service_registry_unavailable", reason: "The service image registry is unavailable.", next_attempt_at: next, last_start: exited })])]);
  const row = await expand("Pinned");
  expect(within(within(row).getByRole("list", { name: "Pinned: service images" })).getByRole("listitem"))
    .toHaveTextContent(/^MongoDB 8\.0\.29: image download failed · The service image registry is unavailable\. · Next try at/);
});

it("says what happened at each kind of failed start, and a recorded success says nothing", async () => {
  const mark = (stage: "exited" | "not_ready" | "not_started", reason_code: string, exit_code?: number) =>
    ({ outcome: "failed", stage, reason_code, exit_code, at }) as const;
  show([ready("starts", "Starts", [
    image(["mongo", "8.0.29"], "available", { last_start: mark("exited", "service_exited", 137) }),
    image(["redis", "7.4.5"], "available", { last_start: mark("not_ready", "service_health_timeout") }),
    image(["postgres", "17.2"], "available", { last_start: mark("not_started", "service_image_unavailable") }),
  ]), ready("checks", "Checks", [
    image(["redis", "7.4.5"], "available", { last_start: mark("not_ready", "service_observation_failed") }),
    image(["mongo", "8.0.29"], "available", { last_start: mark("not_started", "service_check_failed") }),
  ]), ready("later", "Later", [image(["mongo", "8.0.29"], "available", { last_start: { outcome: "started", at } })])]);
  await screen.findByRole("article", { name: "Starts" });
  const lines = within(notices("Starts")!).getAllByRole("listitem");
  expect(lines[0]).toHaveTextContent(/^MongoDB 8\.0\.29 exited with code 137 in your sandbox on 2026-12-07 09:12\. Retry the service in that sandbox, or edit the profile to change the version for new sandboxes\.Edit profile$/);
  expect(lines[1]).toHaveTextContent(/^Redis 7\.4\.5 did not become ready in time in your sandbox on 2026-12-07 09:12\. Retry the service in that sandbox, or edit the profile to change the version for new sandboxes\.Edit profile$/);
  expect(lines[2]).toHaveTextContent(/^PostgreSQL 17\.2 was not started in your sandbox on 2026-12-07 09:12, because its image could not be downloaded\. Retry the service in that sandbox, or edit the profile to change the version for new sandboxes\.Edit profile$/);
  // The Manager could not check readiness: no timeout is implied.
  const [unobserved, kept] = within(notices("Checks")!).getAllByRole("listitem");
  expect(unobserved).toHaveTextContent(/^Redis 7\.4\.5 could not be confirmed ready in your sandbox on 2026-12-07 09:12\. Retry the service in that sandbox, or edit the profile to change the version for new sandboxes\.Edit profile$/);
  // Retry could not check the recorded container and kept it: the service may be running.
  expect(kept).toHaveTextContent(/^MongoDB 8\.0\.29 could not be checked on retry in your sandbox on 2026-12-07 09:12; the existing container was kept\. Retry the service in that sandbox, or edit the profile to change the version for new sandboxes\.Edit profile$/);
  for (const line of [unobserved, kept]) expect(line).not.toHaveTextContent(/in time|was not started/);
  for (const line of [...lines, unobserved, kept]) expect(within(line).getByRole("button", { name: "Edit profile" })).toBeInTheDocument();
  expect(notices("Later")).toBeNull();
});
