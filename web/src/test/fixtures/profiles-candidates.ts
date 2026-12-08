import type { EnvironmentDefinition, EnvironmentProfile, EnvironmentResolution, Preparation } from "../../api";

const definition: EnvironmentDefinition = {
  tools: ["claude", "codex", "gitlab-cli"].map(id => ({ id, selector: { kind: "latest" } })),
  services: [],
};
const pendingDefinition: EnvironmentDefinition = {
  ...definition,
  tools: [
    { id: "claude", selector: { kind: "exact", version: "2.1.329" } },
    ...definition.tools.slice(1),
  ],
};
const ready: EnvironmentResolution = {
  environment_fingerprint: "a".repeat(64),
  workspace_image: "sha256:" + "c".repeat(64),
  local_image: { engine_id: "fixture-engine", image_id: "sha256:" + "c".repeat(64), platform: "linux/amd64" },
  valid_until: "2099-01-01T00:00:00Z",
  tools: [
    { id: "claude", version: "2.1.328" },
    { id: "codex", version: "0.160.0" },
    { id: "gitlab-cli", version: "1.120.0" },
  ],
  services: [],
};
const desired: EnvironmentResolution = {
  environment_fingerprint: "b".repeat(64),
  workspace_image: "",
  valid_until: ready.valid_until,
  tools: [{ id: "claude", version: "2.1.329" }, ...ready.tools.slice(1)],
  services: [],
};

export function profilesCandidateFixtures(observedAt = new Date()) {
  const revision = 2;
  const observed = observedAt.toISOString();
  const timestamps = { created_at: observed, updated_at: observed };
  const published = {
    status: "ready",
    definition,
    revision,
    ready,
    ...timestamps,
  } satisfies Partial<EnvironmentProfile>;
  const preparation = (
    id: string,
    state: Preparation["state"],
    stage: string,
    changes: Partial<Preparation> = {},
  ): Preparation => ({
    identity: `preparation-${id}`,
    profile_revision: revision,
    state,
    stage,
    artifact_generation: 0,
    progress_revision: 0,
    attempt: 0,
    max_attempts: 3,
    infrastructure_retries: 0,
    can_retry: false,
    observed_at: observed,
    percentage: null,
    ...changes,
  });
  const candidate = (
    id: string,
    name: string,
    progress: Preparation,
    fields: Pick<EnvironmentProfile, "candidate" | "desired">,
  ): EnvironmentProfile => ({
    ...published,
    id,
    name,
    ...fields,
    admission: { state: "admitted", release_id: "live-fixture-release", metadata_fresh: true, preparation_id: progress.identity },
    preparation: progress,
  });
  const target = { desired_fingerprint: desired.environment_fingerprint, artifact_generation: 1 };
  const building = { ...target, attempt: 1, progress_revision: 2 };
  const failure = "Claude Code could not be downloaded.";
  const firstBuild = preparation("first-build", "running", "building", building);

  return {
    // A Latest refresh resolves a new target without a pending definition edit.
    queued: candidate("queued-update", "Queued update",
      preparation("queued-update", "queued", "queued", target), { desired }),
    // Explicit edits are projected before a fingerprint is available.
    freezing: candidate("freezing-update", "Freezing update",
      preparation("freezing-update", "running", "freezing_inputs", { attempt: 1, progress_revision: 1 }),
      { candidate: { state: "verifying", definition: pendingDefinition } }),
    building: candidate("building-update", "Building update",
      preparation("building-update", "running", "building", building), { desired }),
    failed: candidate("failed-update", "Failed update",
      preparation("failed-update", "failed", "failed", {
        ...building,
        attempt: 3,
        can_retry: true,
        reason_code: "build_recipe_failed",
        reason: failure,
      }),
      { desired, candidate: { state: "failed", definition: pendingDefinition, reason: failure } }),
    preparing: {
      id: "first-build",
      name: "First build",
      ...timestamps,
      definition,
      revision,
      status: "preparing",
      desired,
      admission: { state: "waiting", reason_code: "environment_preparing", metadata_fresh: false, preparation_id: firstBuild.identity },
      preparation: firstBuild,
    } satisfies EnvironmentProfile,
  };
}

// The six admitted rows from the reported incident, with synthetic identifiers.
export function profilesReviewFixtures(observedAt = new Date()): EnvironmentProfile[] {
  const samples = profilesCandidateFixtures(observedAt);
  const rows = [
    { id: "task-tracker", name: "Task Tracker", source: samples.queued, changesVersion: true },
    { id: "default", name: "Default", source: samples.queued, changesVersion: false },
    { id: "pandbox", name: "pandbox", source: samples.queued, changesVersion: true },
    { id: "chtwrs5", name: "chtwrs5", source: samples.building, changesVersion: true, stage: "freezing_inputs" },
    { id: "chat-server-web", name: "Chat: Server + Web", source: samples.building, changesVersion: false },
    { id: "talkmesh", name: "talkmesh", source: samples.building, changesVersion: false },
  ];
  return rows.map(({ id, name, source, changesVersion, stage }) => ({
    ...source,
    id,
    name,
    desired: changesVersion ? source.desired : { ...source.desired!, tools: source.ready!.tools },
    preparation: {
      ...source.preparation!,
      identity: `preparation-${id}`,
      stage: stage ?? source.preparation!.stage,
    },
    admission: { ...source.admission!, preparation_id: `preparation-${id}` },
  }));
}
