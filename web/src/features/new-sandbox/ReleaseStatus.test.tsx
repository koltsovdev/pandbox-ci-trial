// @vitest-environment jsdom
import profilesData from "../../../../testdata/preparation-projector.json";
import type { EnvironmentProfile } from "../../api";
import { cleanup, render, screen } from "@testing-library/react";
import { afterEach, expect, it } from "vitest";
import { publicReadiness } from "./useEnvironmentProfiles";
import { releaseLabel, ReleaseStatus } from "./PreparationStatus";
import { DateTimeProvider } from "../../ui/DateTime";
const profiles = profilesData as unknown as Record<string, EnvironmentProfile>;
afterEach(cleanup);

it("shows the running release and the real cause of a failed candidate", () => {
  const profile = publicReadiness(profiles.fallback, Date.parse(profiles.fallback.preparation!.observed_at));
  expect(profile.status).toBe("ready");
  const pending = { ...profile, preparation: { ...profile.preparation!, next_attempt_at: "2026-11-20T23:10:23Z" } };
  render(<DateTimeProvider timeZone="Europe/Berlin"><ReleaseStatus profile={pending} /></DateTimeProvider>);
  const status = screen.getByRole("status").textContent ?? "";
  expect(status).toContain(`Running on release ${profile.ready!.environment_fingerprint.slice(0, 8)} (codex 0.154.0`);
  expect(status).toContain(`New release ${profile.desired!.environment_fingerprint.slice(0, 8)} (codex 0.155.0`);
  expect(status).toContain("did not pass: Claude 2.1.316: Claude artifact behavior could not be verified: resume changed identity.");
  expect(status).toContain("Next attempt at 00:10 Europe/Berlin (UTC+01:00).");
});

it("describes a preparing candidate without hiding the running release", () => {
  const profile: EnvironmentProfile = { ...profiles.fallback, preparation: { ...profiles.fallback.preparation!, state: "running", stage: "workspace_verification", reason: undefined, next_attempt_at: undefined } };
  expect(releaseLabel(profile)).toMatch(/^Running on release \w{8} \(codex 0\.154\.0.*\)\. New release \w{8} \(codex 0\.155\.0.*\): verifying environment\.$/);
});

it("stays silent when the release is current or no release runs", () => {
  expect(releaseLabel(profiles.ready)).toBeNull();
  expect(releaseLabel(profiles.building)).toBeNull();
});
