import {
  api,
  type EnvironmentProfile,
  type EnvironmentProfilesSnapshot,
  type PreparationQueue,
} from "../../api";
import { currentIdentity } from "../auth/authContext";
import { mergeProfileProjection } from "./profileOrdering";

type Event =
  | {
      type: "profiles";
      result: EnvironmentProfilesSnapshot;
      receivedAt: number;
    }
  | { type: "queue"; queue?: PreparationQueue; receivedAt: number }
  | { type: "error"; reason: unknown };
const listeners = new Set<(event: Event) => void>();
let identity = currentIdentity();
let profiles: EnvironmentProfilesSnapshot | undefined;
let queue: PreparationQueue | undefined;
let queueReceivedAt = 0;
let profilesReceivedAt = 0;
let streamLive = false;
let streamProfiles = false;
let streamQueue = false;
let sequence = 0;
let queueSequence = 0;
let generation = 0;
let timer = 0;
let fallbackDelay = 2500;
const removed = new Set<string>();
const mutations = new Map<
  string,
  { profile: EnvironmentProfile; after: number }
>();

function checkIdentity() {
  if (identity === currentIdentity()) return;
  identity = currentIdentity();
  profiles = undefined;
  queue = undefined;
  streamLive = streamProfiles = streamQueue = false;
  removed.clear();
  mutations.clear();
  generation++;
}
function notify(event: Event) {
  for (const listener of listeners) listener(event);
}
function acceptProfiles(
  result: EnvironmentProfilesSnapshot,
  receivedAt: number,
) {
  const known = new Map(
    profiles?.profiles.map((profile) => [profile.id, profile]),
  );
  const available = result.profiles
    .filter((profile) => !removed.has(profile.id))
    .map((next) => {
      const previous = known.get(next.id);
      return previous ? mergeProfileProjection(next,previous) : next;
    });
  for (const [id, mutation] of mutations) {
    if (
      Date.parse(result.server_time) <= mutation.after &&
      !available.some((profile) => profile.id === id)
    )
      available.push(mutation.profile);
    else if (Date.parse(result.server_time) > mutation.after)
      mutations.delete(id);
  }
  const baseline =
    profiles?.server_time === result.server_time
      ? profilesReceivedAt
      : receivedAt;
  profiles = { ...result, profiles: available };
  profilesReceivedAt = baseline;
  notify({ type: "profiles", result: profiles, receivedAt });
}
export function acceptPreparationQueue(
  next: PreparationQueue,
  freshForMS?: number,
) {
  checkIdentity();
  if (
    queue &&
    (next.configured_revision < queue.configured_revision ||
      (next.configured_revision === queue.configured_revision &&
        Date.parse(next.observed_at) < Date.parse(queue.observed_at)))
  )
    return;
  queueReceivedAt = performance.now();
  if (freshForMS !== undefined) next = { ...next, fresh_for_ms: freshForMS };
  queue = next;
  notify({ type: "queue", queue, receivedAt: queueReceivedAt });
}

// Workspace snapshots and deltas feed the same source used by both screens.
// A disconnected stream falls back to one reader per browser, irrespective of
// the number of mounted consumers. CRUD invalidates outstanding REST reads.
export function acceptProfileStream(value: {
  live: boolean;
  profiles?: EnvironmentProfile[];
  preparation?: PreparationQueue;
  profilesObservedAt?: string;
  profilesHealthy?: boolean;
  preparationHealthy?: boolean;
  preparationFreshForMS?: number;
}) {
  checkIdentity();
  streamLive = value.live;
  streamProfiles = Boolean(value.profiles && value.profilesHealthy !== false);
  streamQueue = Boolean(
    value.preparation && value.preparationHealthy !== false,
  );
  if (!value.live) {
    fallbackDelay = 2500;
    if (listeners.size && !timer) timer = window.setTimeout(refresh, 2500);
    return;
  }
  if (streamProfiles && streamQueue) {
    window.clearTimeout(timer);
    timer = 0;
    fallbackDelay = 2500;
  }
  if (streamProfiles && value.profiles) {
    sequence++;
    acceptProfiles(
      {
        profiles: value.profiles,
        server_time: value.profilesObservedAt || new Date().toISOString(),
      },
      performance.now(),
    );
  }
  if (streamQueue && value.preparation) {
    queueSequence++;
    acceptPreparationQueue(value.preparation, value.preparationFreshForMS);
  } else if (value.preparationHealthy === false)
    notify({ type: "queue", receivedAt: 0 });
}

function refresh(bootstrap = false) {
  checkIdentity();
  if (timer) window.clearTimeout(timer);
  timer = 0;
  // One read supports a live older server without these optional resources.
  // Periodic fallback belongs exclusively to a disconnected Workspace.
  if (streamLive && !bootstrap) return;
  const observedGeneration = generation;
  if (!(streamLive && streamProfiles)) {
    const request = ++sequence;
    const started = performance.now();
    void api
      .environmentProfiles()
      .then((result) => {
        if (
          !listeners.size ||
          observedGeneration !== generation ||
          request !== sequence
        )
          return;
        if (!Array.isArray(result?.profiles))
          throw new Error("Environment profiles could not be read.");
        acceptProfiles(result, started);
      })
      .catch((reason) => {
        if (
          listeners.size &&
          observedGeneration === generation &&
          request === sequence
        )
          notify({ type: "error", reason });
      });
  }
  if (!(streamLive && streamQueue)) {
    const request = ++queueSequence;
    void api
      .preparationQueue()
      .then((result) => {
        if (
          listeners.size &&
          observedGeneration === generation &&
          request === queueSequence
        )
          acceptPreparationQueue(result);
      })
      .catch(() => {
        if (
          listeners.size &&
          observedGeneration === generation &&
          request === queueSequence
        )
          notify({ type: "queue", receivedAt: 0 });
      });
  }
  if (listeners.size && !streamLive) {
    timer = window.setTimeout(refresh, fallbackDelay);
    fallbackDelay = Math.min(30000, fallbackDelay * 2);
  }
}

export function subscribeProfiles(listener: (event: Event) => void) {
  checkIdentity();
  listeners.add(listener);
  if (profiles)
    listener({
      type: "profiles",
      result: profiles,
      receivedAt: profilesReceivedAt,
    });
  if (queue) listener({ type: "queue", queue, receivedAt: queueReceivedAt });
  if (listeners.size === 1) {
    fallbackDelay = 2500;
    refresh(true);
  }
  return () => {
    listeners.delete(listener);
    if (!listeners.size) {
      window.clearInterval(timer);
      generation++;
      // Only a live workspace owns cached state when no UI consumer exists.
      if (!streamLive) {
        profiles = undefined;
        queue = undefined;
        removed.clear();
        mutations.clear();
      }
    }
  };
}
export function publishProfile(profile: EnvironmentProfile) {
  generation++;
  const serverNow = profiles
    ? Date.parse(profiles.server_time) + performance.now() - profilesReceivedAt
    : Date.now();
  mutations.set(profile.id, { profile, after: serverNow });
  const current = profiles?.profiles ?? [];
  acceptProfiles(
    {
      profiles: current.some((item) => item.id === profile.id)
        ? current.map((item) => (item.id === profile.id ? profile : item))
        : [...current, profile],
      server_time: new Date(serverNow).toISOString(),
    },
    performance.now(),
  );
}
export function removeProfile(id: string) {
  generation++;
  removed.add(id);
  mutations.delete(id);
  if (profiles)
    acceptProfiles(
      {
        ...profiles,
        profiles: profiles.profiles.filter((profile) => profile.id !== id),
      },
      performance.now(),
    );
}
export function invalidateProfileReads() {
  generation++;
}
