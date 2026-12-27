// @vitest-environment jsdom
import "@testing-library/jest-dom/vitest";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { MantineProvider } from "@mantine/core";
import type { ReactNode } from "react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { api, type EnvironmentProfile, type Preparation } from "../../api";
import { DateTimeProvider } from "../../ui/DateTime";
import { EnvironmentSelect } from "../new-sandbox/EnvironmentProfiles";
import { ProfilesPanel } from "./ProfilesPanel";

// The published release keeps admitting sandboxes while a Latest version
// check fails: the server reports the profile as ready, with a failed
// preparation that can be retried and no newer target to update to.
const published = { workspace_image: "image", environment_fingerprint: "published", valid_until: "2026-01-01T00:00:00Z",
  tools: [{ id: "github-cli", version: "2.80.0" }], services: [{ id: "postgres", version: "19.0", image: "postgres" }] };
const failedCheck: Preparation = {
  identity: "catalog", profile_revision: 4, state: "failed", stage: "resolving_versions", artifact_generation: 0,
  progress_revision: 3, attempt: 1, max_attempts: 3, infrastructure_retries: 0, reason_code: "upstream_denied",
  reason: "The version provider rejected the request.", component: "PostgreSQL", failed_at: "2026-12-10T18:14:00Z",
  retry_available_at: "2026-01-01T00:00:00Z", can_retry: true, observed_at: new Date().toISOString(), percentage: null,
};
const backend: EnvironmentProfile = {
  id: "backend", name: "Backend", revision: 4, status: "ready", ready: published, desired: published,
  definition: { tools: [{ id: "github-cli", selector: { kind: "latest" } }], services: [{ id: "postgres", selector: { kind: "latest" } }] },
  admission: { state: "admitted", metadata_fresh: false }, preparation: failedCheck,
};
const later = new Date(Date.now() + 3_600_000).toISOString();
const cooling: EnvironmentProfile = { ...backend, id: "cooling", name: "Cooling", preparation: { ...failedCheck, can_retry: false, retry_available_at: later } };
const backingOff: EnvironmentProfile = { ...backend, id: "waiting", name: "Waiting", preparation: { ...failedCheck, state: "retry_wait",
  reason_code: "upstream_unavailable", reason: "The version provider is temporarily unavailable.", component: "Node.js", attempt: 3, next_attempt_at: later } };
// A profile-owned failure Pandbox backs off from, with a Retry already requested.
const pending: EnvironmentProfile = { ...backend, id: "pending", name: "Pending", preparation: { ...failedCheck, state: "retry_wait",
  reason_code: "service_identity_incomplete", reason: "The saved version of this service has no image digest.", attempt: 2, next_attempt_at: later, can_retry: false } };
const unitFailed: EnvironmentProfile = { ...backend, id: "unit", name: "Unit", desired: { ...published, environment_fingerprint: "target" },
  preparation: { ...failedCheck, stage: "failed", artifact_generation: 2, desired_fingerprint: "target", reason_code: "tool_version_unsupported",
    reason: "Codex 0.174.0 — This version cannot be installed.", component: "Codex 0.174.0", failed_at: undefined } };
// A pinned version the check rejects can only be replaced.
const exactPin: EnvironmentProfile = { ...backend, id: "exact", name: "Exact", preparation: { ...failedCheck, reason_code: "invalid_metadata",
  reason: "The version provider returned an invalid response.", component: "Go", selector_kind: "exact" } };
// While the next attempt is due or running, the record keeps its failure but
// has no next attempt time.
const retrying: EnvironmentProfile = { ...backend, id: "retrying", name: "Retrying", preparation: { ...failedCheck, state: "retry_wait",
  reason_code: "preparation_timeout", reason: "Preparing this profile took too long.", component: undefined, attempt: 3 } };
const neverReady: EnvironmentProfile = { ...backend, id: "new", name: "New", status: "failed", ready: undefined,
  admission: { state: "rejected", reason_code: "upstream_denied", metadata_fresh: false } };

const wrap = (children: ReactNode) => <MantineProvider><DateTimeProvider timeZone="UTC">{children}</DateTimeProvider></MantineProvider>;
// The help paragraph mixes text with <time> elements.
const paragraph = (scope: HTMLElement, start: string) =>
  within(scope).getByText((_, element) => element?.tagName === "P" && (element.textContent ?? "").startsWith(start));
function listProfiles(...profiles: EnvironmentProfile[]) {
  vi.mocked(api.environmentProfiles).mockResolvedValue({ profiles, server_time: new Date().toISOString() });
}

beforeEach(() => {
  vi.stubGlobal("matchMedia", vi.fn().mockReturnValue({ matches: false, addEventListener: vi.fn(), removeEventListener: vi.fn() }));
  vi.spyOn(api, "apiConnections").mockResolvedValue({ api_connections: [] });
  vi.spyOn(api, "environmentProfiles");
  vi.spyOn(api, "preparationQueue").mockResolvedValue({ configured_concurrency: 2, effective_concurrency: 2, configured_revision: 1,
    effective_revision: 1, active_count: 0, available_count: 2, queued_count: 0, worker_state: "ready", observed_at: new Date().toISOString(), revision: 1 });
});
afterEach(() => { cleanup(); vi.restoreAllMocks(); vi.unstubAllGlobals(); });

it("names the failed version check, the fix and the working release beside Retry", async () => {
  listProfiles(backend);
  const retry = vi.spyOn(api, "retryEnvironmentProfile").mockResolvedValue({ profile: { ...backend,
    preparation: { ...failedCheck, state: "running", reason: undefined, reason_code: undefined, can_retry: false } } });
  render(wrap(<ProfilesPanel />));
  const row = await screen.findByRole("article", { name: "Backend" });
  const reason = "PostgreSQL: The version provider rejected the request.";
  expect(within(row).getByRole("status")).toHaveTextContent(reason);
  expect(paragraph(row, "Sandboxes")).toHaveTextContent(
    /^Sandboxes still start from the current release\. Pin a PostgreSQL version to skip this check\. Failed 2026-12-10 18:14 UTC\.$/);
  expect(within(row).getByRole("button", { name: "Backend" })).toHaveAccessibleDescription(`Ready ${reason}`);

  fireEvent.click(within(row).getByRole("button", { name: "Edit profile" }));
  expect(await screen.findByRole("textbox", { name: "Profile name" })).toHaveValue("Backend");
  fireEvent.click(screen.getByRole("button", { name: "Cancel" }));

  fireEvent.click(within(row).getByRole("button", { name: "Retry" }));
  await waitFor(() => expect(retry).toHaveBeenCalledWith(expect.objectContaining({ id: "backend" })));
  await waitFor(() => expect(within(row).queryByRole("button", { name: "Retry" })).toBeNull());
  expect(within(row).queryByText(reason)).toBeNull();
});

it("keeps the reason while Retry cools down or is pending, while Pandbox backs off and on a failed update", async () => {
  listProfiles(cooling, backingOff, pending, unitFailed);
  render(wrap(<ProfilesPanel />));
  const cool = await screen.findByRole("article", { name: "Cooling" });
  expect(within(cool).getByRole("status")).toHaveTextContent("PostgreSQL: The version provider rejected the request.");
  expect(within(cool).queryByRole("button", { name: "Retry" })).toBeNull();
  expect(paragraph(cool, "Sandboxes")).toHaveTextContent(/Failed 2026-12-10 18:14 UTC\. Retry available at \d\d:\d\d UTC\.$/);

  const wait = screen.getByRole("article", { name: "Waiting" });
  expect(within(wait).getByText("Node.js: The version provider is temporarily unavailable.")).toBeVisible();
  expect(paragraph(wait, "Sandboxes")).toHaveTextContent(/^Sandboxes still start from the current release\. 3 attempts failed\. Next attempt at \d\d:\d\d UTC\.$/);
  expect(within(wait).getByRole("button", { name: "Retry" })).toBeVisible();
  expect(within(wait).queryByRole("button", { name: "Edit profile" })).toBeNull();

  const requested = screen.getByRole("article", { name: "Pending" });
  expect(within(requested).getByRole("status")).toHaveTextContent("PostgreSQL: The saved version of this service has no image digest.");
  expect(paragraph(requested, "Sandboxes")).toHaveTextContent(
    /^Sandboxes still start from the current release\. Edit the profile to choose another version\. 2 attempts failed\. Next attempt at \d\d:\d\d UTC\.$/);
  expect(within(requested).getByRole("button", { name: "Edit profile" })).toBeVisible();
  expect(within(requested).queryByRole("button", { name: "Retry" })).toBeNull();

  const unit = screen.getByRole("article", { name: "Unit" });
  const reason = "Codex 0.174.0 — This version cannot be installed.";
  expect(within(unit).getByText("Update failed")).toBeVisible();
  expect(within(unit).getByText(reason)).toBeVisible();
  fireEvent.click(within(unit).getByRole("button", { name: "Unit" }));
  expect(within(unit).getAllByText(reason, { exact: false })).toHaveLength(1);
  expect(within(unit).getAllByRole("button", { name: "Retry" })).toHaveLength(1);
});

it("asks to replace a pinned version and says when Pandbox is already trying again", async () => {
  listProfiles(exactPin, retrying);
  render(wrap(<ProfilesPanel />));
  const exact = await screen.findByRole("article", { name: "Exact" });
  expect(within(exact).getByRole("status")).toHaveTextContent("Go: The version provider returned an invalid response.");
  expect(paragraph(exact, "Sandboxes")).toHaveTextContent(
    /^Sandboxes still start from the current release\. Edit the profile to choose another version\. Failed 2026-12-10 18:14 UTC\.$/);
  expect(within(exact).getByRole("button", { name: "Edit profile" })).toBeVisible();

  const again = screen.getByRole("article", { name: "Retrying" });
  expect(within(again).getByRole("status")).toHaveTextContent(/^Preparing this profile took too long\.$/);
  expect(paragraph(again, "Sandboxes")).toHaveTextContent(
    /^Sandboxes still start from the current release\. 3 attempts failed, the last at 2026-12-10 18:14 UTC\. Trying again now\.$/);
  expect(within(again).queryByRole("button", { name: "Edit profile" })).toBeNull();
  expect(within(again).getByRole("button", { name: "Retry" })).toBeVisible();
});

it("does not promise a working release when none is admitted", async () => {
  listProfiles(neverReady);
  render(wrap(<ProfilesPanel />));
  const row = await screen.findByRole("article", { name: "New" });
  expect(within(row).getByRole("status")).toHaveTextContent("PostgreSQL: The version provider rejected the request.");
  expect(paragraph(row, "Pin")).toHaveTextContent(/^Pin a PostgreSQL version to skip this check\. Failed 2026-12-10 18:14 UTC\.$/);
  expect(within(row).queryByText(/still start/)).toBeNull();
  expect(within(row).getByRole("button", { name: "Retry" })).toBeVisible();
});

it("shows the same reason beside Retry in the New sandbox picker", () => {
  const retry = vi.fn();
  render(wrap(<EnvironmentSelect profiles={[backend]} selected={backend} onSelect={() => {}} onCreate={() => {}} onEdit={() => {}} onRetry={retry} />));
  expect(screen.getByRole("status")).toHaveTextContent("PostgreSQL: The version provider rejected the request.");
  expect(paragraph(document.body, "Sandboxes")).toHaveTextContent(
    /^Sandboxes still start from the current release\. Pin a PostgreSQL version to skip this check\. Failed 2026-12-10 18:14 UTC\.$/);
  fireEvent.click(screen.getByRole("button", { name: "Retry" }));
  expect(retry).toHaveBeenCalledOnce();
});
