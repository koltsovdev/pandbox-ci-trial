import type { EnvironmentProfile } from "../../api";

export function preparationIsOlder(next: EnvironmentProfile, previous: EnvironmentProfile): boolean {
  if (next.revision !== previous.revision) return next.revision < previous.revision;
  const a = next.preparation, b = previous.preparation;
  if (!a || !b) return false;
  // observed_at orders whole projector snapshots. Source counters only order
  // observations of that source; publication, profile work and Ready do not
  // share a generation or progress sequence.
  if (Date.parse(a.observed_at) < Date.parse(b.observed_at)) return true;
  if (a.desired_fingerprint !== b.desired_fingerprint) return false;
  if (a.artifact_generation > 0 && b.artifact_generation > 0) {
    if (a.artifact_generation !== b.artifact_generation)
      return a.artifact_generation < b.artifact_generation;
    if (a.identity === b.identity) return a.progress_revision < b.progress_revision;
  }
  return false;
}


// Assignment CAS is independent of preparation clocks and definition revision.
export function mergeProfileProjection(next: EnvironmentProfile, previous: EnvironmentProfile): EnvironmentProfile {
 const projected = preparationIsOlder(next,previous) ? previous : next;
 const assignments = (next.api_connections_revision ?? 0) >= (previous.api_connections_revision ?? 0) ? next : previous;
 return {...projected,api_connection_ids:assignments.api_connection_ids,api_connections_revision:assignments.api_connections_revision};
}

// Default is the system profile: it leads every profile list, and the user's
// profiles follow by name.
export function profileListOrder(profiles: EnvironmentProfile[]): EnvironmentProfile[] {
  return [...profiles].sort((a, b) => Number(b.id === "default") - Number(a.id === "default")
    || a.name.localeCompare(b.name, undefined, { sensitivity: "base", numeric: true })
    || a.id.localeCompare(b.id));
}
