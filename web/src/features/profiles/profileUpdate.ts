import type { ComponentKind, EnvironmentDefinition, EnvironmentProfile, EnvironmentResolution, Preparation } from "../../api";
import { components } from "../new-sandbox/components";

export const updateLabels = {
  running: "Updating",
  queued: "Update queued",
  retry_wait: "Waiting to retry",
  failed: "Update failed",
  blocked: "Update paused",
  unknown: "Builder unavailable",
} satisfies Record<Exclude<Preparation["state"], "ready">, string>;

export function hasReleaseUpdate(profile: EnvironmentProfile): boolean {
  if (profile.status !== "ready" || !profile.ready || profile.preparation?.state === "ready") return false;
  if (profile.candidate) return true;
  const { preparation } = profile;
  if (!preparation) return false;
  if (preparation.state === "retry_wait" && preparation.source) return true;
  const target = preparation.desired_fingerprint ?? profile.desired?.environment_fingerprint;
  if (target && target !== profile.ready.environment_fingerprint) return true;

  // A catalog can refresh while Latest still resolves to the published versions.
  // Profile-owned work can start before a different fingerprint is available.
  return preparation.stage === "freezing_inputs" || preparation.stage === "service_images"
    || (preparation.stage !== "resolving_versions" && preparation.artifact_generation > 0);
}

export function preparationPercentage(preparation?: Preparation): number | null {
  const percentage = preparation?.percentage;
  return typeof percentage === "number" && Number.isFinite(percentage)
    ? Math.round(Math.min(100, Math.max(0, percentage))) : null;
}

type ComponentVersion = { kind: ComponentKind; id: string; version?: string; mongoMode?: string };
type ComponentChange = { kind: ComponentKind; id: string } & (
  | { type: "added" | "removed" | "settings" }
  | { type: "version"; currentVersion: string; targetVersion: string }
);

function resolutionVersions(resolution: EnvironmentResolution) {
  const versions: ComponentVersion[] = [
    ...(resolution.tools ?? []).map(({ id, version }): ComponentVersion => ({ kind: "tools", id, version })),
    ...(resolution.services ?? []).map(({ id, version, mongo_mode }): ComponentVersion => ({
      kind: "services", id, version, mongoMode: id === "mongo" ? mongo_mode ?? "standalone" : undefined,
    })),
  ];
  if (resolution.browser) versions.push({ kind: "browser", ...resolution.browser });
  return new Map(versions.map(item => [`${item.kind}:${item.id}`, item]));
}

function definitionVersions(definition: EnvironmentDefinition) {
  return new Map(components(definition).map(({ key, kind, choice }): [string, ComponentVersion] => [key, {
    kind,
    id: choice.id,
    version: choice.selector.kind === "exact" ? choice.selector.version : undefined,
    mongoMode: kind === "services" && choice.id === "mongo" ? choice.mongo_mode ?? "standalone" : undefined,
  }]));
}

export function updatedComponentVersions(profile: EnvironmentProfile): ComponentChange[] | undefined {
  const { ready, desired, preparation, candidate } = profile;
  if (!ready) return;
  const current = resolutionVersions(ready);
  const fingerprint = preparation?.desired_fingerprint;
  const resolved = desired && (!fingerprint || fingerprint === desired.environment_fingerprint)
    && (!candidate || fingerprint);
  // Pending edits show known additions and removals before Latest is resolved.
  const target = resolved ? resolutionVersions(desired) : candidate ? definitionVersions(candidate.definition) : null;
  if (!target) return;
  const all = new Map([...target, ...current]);
  return [...all].flatMap(([key, { kind, id }]): ComponentChange[] => {
    const before = current.get(key);
    const after = target.get(key);
    if (!before) return [{ kind, id, type: "added" }];
    if (!after) return [{ kind, id, type: "removed" }];
    if (before.version && after.version && before.version !== after.version) {
      return [{ kind, id, type: "version", currentVersion: before.version, targetVersion: after.version }];
    }
    return before.mongoMode !== after.mongoMode ? [{ kind, id, type: "settings" }] : [];
  });
}
