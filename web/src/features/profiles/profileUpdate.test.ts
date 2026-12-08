import { describe, expect, it } from "vitest";
import { profilesCandidateFixtures } from "../../test/fixtures/profiles-candidates";
import type { EnvironmentProfile, Preparation } from "../../api";
import { hasReleaseUpdate, preparationPercentage, updatedComponentVersions } from "./profileUpdate";

const profiles = profilesCandidateFixtures();

describe("admitted release updates", () => {
  it.each(["queued", "freezing", "building", "failed"] as const)("detects %s preparation", scenario => {
    expect(hasReleaseUpdate(profiles[scenario])).toBe(true);
  });

  it.each(["retry_wait", "blocked", "unknown"] as const)("keeps a release update during %s", state => {
    const profile = { ...profiles.building, preparation: { ...profiles.building.preparation!, state } };
    expect(hasReleaseUpdate(profile)).toBe(true);
  });

  it("detects freezing with a previous fingerprint and no pending edit", () => {
    const profile: EnvironmentProfile = {
      ...profiles.freezing,
      candidate: undefined,
      desired: profiles.freezing.ready,
      preparation: {
        ...profiles.freezing.preparation!,
        desired_fingerprint: profiles.freezing.ready!.environment_fingerprint,
      },
    };
    expect(hasReleaseUpdate(profile)).toBe(true);
    expect(updatedComponentVersions({ ...profile, desired: undefined })).toBeUndefined();
  });

  it("ignores background catalog activity when there is no other update evidence", () => {
    const { ready } = profiles.building;
    const preparation: Preparation = {
      ...profiles.freezing.preparation!,
      stage: "resolving_versions",
      desired_fingerprint: ready!.environment_fingerprint,
    };
    const background = { ...profiles.building, desired: ready, preparation };
    expect(hasReleaseUpdate(background)).toBe(false);
    expect(hasReleaseUpdate({ ...background, desired: undefined, preparation: { ...preparation, desired_fingerprint: undefined } })).toBe(false);
    expect(hasReleaseUpdate({ ...background, preparation: undefined })).toBe(false);
  });

  it("clears the update on Ready and excludes a first build", () => {
    expect(hasReleaseUpdate(profiles.preparing)).toBe(false);
    const published: EnvironmentProfile = {
      ...profiles.building,
      ready: profiles.building.desired,
      preparation: { ...profiles.building.preparation!, state: "ready", stage: "ready" },
    };
    expect(hasReleaseUpdate(published)).toBe(false);
    expect(updatedComponentVersions(published)).toEqual([]);
  });
});

it("keeps zero distinct from an unavailable percentage", () => {
  const { preparation } = profiles.preparing;
  expect(preparationPercentage(preparation)).toBeNull();
  expect(preparationPercentage({ ...preparation, percentage: 0 })).toBe(0);
  expect(preparationPercentage({ ...preparation, percentage: 67 })).toBe(67);
});

it("reports only changed, added and removed components when both resolutions are known", () => {
  const { building, freezing } = profiles;
  const profile: EnvironmentProfile = {
    ...building,
    ready: { ...building.ready!, browser: { id: "playwright-chromium", version: "1.56.0" } },
    desired: {
      ...building.desired!,
      services: [{ id: "mongo", version: "8.0.4", image: "fixture" }],
    },
  };
  expect(updatedComponentVersions(profile)).toEqual([
    { kind: "tools", id: "claude", type: "version", currentVersion: "2.1.328", targetVersion: "2.1.329" },
    { kind: "services", id: "mongo", type: "added" },
    { kind: "browser", id: "playwright-chromium", type: "removed" },
  ]);
  expect(updatedComponentVersions(freezing)).toEqual([
    { kind: "tools", id: "claude", type: "version", currentVersion: "2.1.328", targetVersion: "2.1.329" },
  ]);
  expect(updatedComponentVersions({ ...profile, desired: profile.ready })).toBeUndefined();
});

it("describes a pending component edit without inventing unresolved Latest versions", () => {
  const profile = profiles.freezing;
  const definition = profile.candidate!.definition;
  const added = { id: "go", selector: { kind: "latest" as const } };
  const edited: EnvironmentProfile = {
    ...profile,
    candidate: { state: "verifying", definition: { ...definition, tools: [definition.tools[1], added] } },
  };
  expect(updatedComponentVersions(edited)).toEqual([
    { kind: "tools", id: "go", type: "added" },
    { kind: "tools", id: "claude", type: "removed" },
    { kind: "tools", id: "gitlab-cli", type: "removed" },
  ]);
});
