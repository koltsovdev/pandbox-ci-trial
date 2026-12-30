import { profileDefinitionChanged, saveProfileDefinition, saveProfileAssignments, type ProfileDraft } from "./profileSave";
import { startEditor, type Editor } from "./ProfileEditor";
import type { APIConnectionList } from "../api-connections/ProfileAPIConnections";
import { preparationIsOlder, mergeProfileProjection } from "./profileOrdering";
import { subscribeProfiles, publishProfile, removeProfile, invalidateProfileReads } from "./profileSource";
import { useProtectedRead } from '../auth/useProtectedRead';
import { resourceError, reportResourceError, isAuthInterruption, isMFARejection } from '../auth/authOutcome';
import { useEffect, useRef, useState } from "react";
import {
  api,
  APIError,
  type EnvironmentDefinition,
  type EnvironmentProfile,
  type PreparationQueue,
} from "../../api";
// Receipt freshness is independent of the backend worker heartbeat budget.
const preparationQueueReceiptAgeMS = 15_000;

export function useEnvironmentProfiles(
  opened: boolean,
  selectedID: string,
  onSelect: (profile: EnvironmentProfile | null) => void,
) {
  const [profiles, setProfiles] = useState<EnvironmentProfile[]>([]);
  const [error, setError] = useState("");
  const [queueState, setQueueState] = useState<{queue?: PreparationQueue; receivedAt: number}>({receivedAt: 0});
  const [serverClock, setServerClock] = useState<{
    epoch: number;
    observed: number;
  } | null>(null);
  const [clockTick, setClockTick] = useState(() => performance.now());
  const selectedRef = useRef(onSelect);
  selectedRef.current = onSelect;
  const selectedIDRef = useRef(selectedID);
  selectedIDRef.current = selectedID;
  const publishedRef = useRef("");
  const removedIDs = useRef(new Set<string>());
  const removing = useRef(false);
  const archiveError = useRef(false);
  const pendingArchive = useRef<EnvironmentProfile | null>(null);
  const serverNow = serverClock
    ? serverClock.epoch + clockTick - serverClock.observed
    : Date.now();
  const selectedStored =
    profiles.find((item) => item.id === selectedID) ??
    profiles.find((item) => item.id === "default");
  const selected = selectedStored && publicReadiness(selectedStored, serverNow);

  useEffect(() => {
    if (!opened) {
      publishedRef.current = "";
      return;
    }
    const timer = window.setInterval(
      () => setClockTick(performance.now()),
      250,
    );
    return () => window.clearInterval(timer);
  }, [opened]);

  useEffect(() => {
    if (!opened) return;
    // A choice made after this render committed belongs to a later render;
    // publishing this render's selection would override it.
    if (selectedIDRef.current !== selectedID) return;
    const key = selected ? JSON.stringify(selected) : "missing";
    if (publishedRef.current === key) return;
    publishedRef.current = key;
    selectedRef.current(selected ?? null);
  }, [opened, selected, selectedID]);

  useProtectedRead(() => {
    if (!opened) return;
    return subscribeProfiles(event => {
      if (event.type === "queue") {
        setQueueState(previous => event.queue ? event : { queue: previous.queue, receivedAt: -Infinity });
        return;
      }
      if (event.type === "error") {
        if (!archiveError.current) reportResourceError(setError, event.reason);
        return;
      }
      const available = event.result.profiles;
      setProfiles(current => available.filter(next => !removedIDs.current.has(next.id)).map(next => {
        const previous = current.find(item => item.id === next.id);
        return previous ? mergeProfileProjection(next,previous) : next;
      }));
      const serverNow = Date.parse(event.result.server_time);
      if (Number.isFinite(serverNow))
        setServerClock(previous => previous && serverNow < previous.epoch + event.receivedAt - previous.observed
          ? previous : { epoch: serverNow, observed: event.receivedAt });
      const pending = pendingArchive.current;
      if (pending && !removing.current) {
        pendingArchive.current = null;
        if (!available.some(profile => profile.id === pending.id)) completeArchive(pending.id, available);
        else {
          archiveError.current = true;
          setError('The profile is still present. Review it and delete it again if needed.');
        }
      } else if (!archiveError.current) setError("");
    });
  }, [opened]);

  // Every explicit choice goes through here, so a pending publication from an
  // earlier render can tell that it is stale.
  const select = (profile: EnvironmentProfile) => {
    selectedIDRef.current = profile.id;
    selectedRef.current(profile);
  };
  const publish = (profile: EnvironmentProfile, selectProfile = true) => {
    publishProfile(profile);
    setProfiles((current) =>
      current.some((item) => item.id === profile.id)
        ? current.map((item) => (item.id === profile.id ? profile : item))
        : [...current, profile],
    );
    if (selectProfile) select(profile);
    archiveError.current = false;
    setError("");
  };
  const saveDraft = async (draft: ProfileDraft, onSaved?: (profile: EnvironmentProfile) => void) => {
    if (removing.current) throw new Error("Profile deletion is already in progress.");
    let created: EnvironmentProfile | undefined;
    try {
      let profile = await saveProfileDefinition(draft);
      if (profileDefinitionChanged(draft)) {
        if (!draft.base) created = profile;
        publish(profile);
        // Keep the reviewed assignment revision until its independent CAS succeeds.
        onSaved?.({...profile, api_connection_ids: draft.base?.api_connection_ids ?? [], api_connections_revision: draft.base?.api_connections_revision ?? 0});
      }
      const assigned = await saveProfileAssignments(draft, profile);
      if (assigned !== profile) {
        publish(assigned);
        onSaved?.(assigned);
      }
      return assigned;
    } catch (reason) {
      await saveFailure(reason, created && `${created.name} was created, but its API connections were not saved: `);
      throw reason;
    }
  };
  const saveFailure = async (reason: unknown, context = "") => {
    if (reason instanceof APIError && reason.code === "api_connection_conflict") {
      try {
        const snapshot = await api.environmentProfiles();
        for (const profile of snapshot.profiles) publishProfile(profile);
      } catch { /* Retain the draft if current assignments cannot be read. */ }
    }
    setError(context + (reason instanceof APIError && ["profile_revision_conflict", "profile_not_found"].includes(reason.code ?? "")
      ? "Profile changed or was archived in another browser. Reload it before saving your draft." : message(reason)));
  };
  const save = (base: EnvironmentProfile | null, name: string, definition: EnvironmentDefinition) => saveDraft({base, name, definition});
  const saveEditor = (editor: Editor, list: APIConnectionList, onChange: (update: (current: Editor | null) => Editor | null) => void) => {
    // An unloaded list cannot tell deleted IDs apart, so the assignment write waits for it.
    const ids = list.phase === "ready" ? editor.apiConnectionIDs.filter(id => list.connections.some(connection => connection.id === id)) : undefined;
    // A created profile is edited from then on, so a failed assignment is retried alone.
    return saveDraft({...editor, ids}, profile => onChange(current => current && (current.base ? {...current, base: profile}
      : {...startEditor(profile, true), apiConnectionIDs: current.apiConnectionIDs, created: true})));
  };
  const completeArchive = (id: string, available = profiles) => {
    pendingArchive.current = null;
    removedIDs.current.add(id);
    removeProfile(id);
    setProfiles(current => current.filter(profile => profile.id !== id));
    if (selectedIDRef.current === id) {
      const fallback = available.find(profile => profile.id === 'default');
      selectedRef.current(fallback ? publicReadiness(fallback, serverNow) : null);
    }
    archiveError.current = false;
    setError('');
  };
  const archive = async (base: EnvironmentProfile) => {
    if (removing.current) throw new Error("Profile deletion is already in progress.");
    if (base.id === "default") throw new Error("Default cannot be deleted.");
    pendingArchive.current = null;
    removing.current = true;
    invalidateProfileReads();
    try {
      try {
        await boundedRequest(signal => api.archiveEnvironmentProfile(base, signal));
      } catch (reason) {
        if (isAuthInterruption(reason)) {
          // A rejected request was not admitted. Keep the draft and require a
          // new explicit delete; do not pin an unknown-outcome warning.
          archiveError.current = isMFARejection(reason);
          if (isMFARejection(reason)) setError('Deletion was not submitted. Review the profile and delete it again after verifying your identity.');
          throw reason;
        }
        const conflict = reason instanceof APIError && reason.code === "profile_revision_conflict";
        // A transport failure may have lost the successful DELETE acknowledgement.
        // Only an authoritative response about this exact ID proves removal.
        let absent = reason instanceof APIError && reason.code === "profile_not_found";
        if (!absent) {
          try {
            const result = await boundedRequest(signal => api.environmentProfiles(signal));
            absent = Array.isArray(result.profiles) && !result.profiles.some(profile => profile.id === base.id);
            const currentProfile = result.profiles?.find(profile => profile.id === base.id);
            if (currentProfile) {
              setProfiles(current => current.map(profile => profile.id === base.id && !preparationIsOlder(currentProfile, profile) ? currentProfile : profile));
            }
          } catch {
            // Unavailable read-back leaves the outcome unknown, not deleted.
          }
        }
        if (!absent) {
          if (!conflict) pendingArchive.current = base;
          archiveError.current = true;
          setError(conflict
            ? "Profile changed in another browser. Reload it before deleting."
            : "Profile deletion could not be confirmed. Try again.");
          throw reason;
        }
      }
      completeArchive(base.id);
    } finally {
      removing.current = false;
    }
  };
  // The live definition keeps serving; a stale revision reports the usual reload hint.
  const discardCandidate = async (base: EnvironmentProfile) => {
    try {
      const { profile } = await api.discardEnvironmentCandidate(base);
      // A pencil can edit another card. Refresh the choice only if it is still this profile.
      publish(profile, selectedIDRef.current === profile.id);
    } catch (reason) {
      await saveFailure(reason);
      throw reason;
    }
  };
  const retry = async (profile = selected) => {
    if (!profile?.preparation?.can_retry) return;
    try {
      publish((await api.retryEnvironmentProfile(profile)).profile);
    } catch (reason) {
      setError(message(reason));
    }
  };
  return {
    profiles: profiles.map((profile) => publicReadiness(profile, serverNow)),
    queueNow: serverNow,
    selected,
    select,
    queue: queueState.queue && (clockTick - queueState.receivedAt <= (queueState.queue.fresh_for_ms ?? preparationQueueReceiptAgeMS) ? queueState.queue : {
      ...queueState.queue, worker_state: "unavailable" as const, available_count: null, reason: "Checking preparation state",
    }),
    error,
    setError: (value: string) => { archiveError.current = false; setError(value); },
    save,
    saveEditor,
    discardCandidate,
    archive,
    retry,
  };
}
function message(reason: unknown): string {
  return resourceError(reason, "Environment profile is unavailable");
}

function hasLatest(profile: EnvironmentProfile): boolean {
  return (
    profile.definition.tools.some((item) => item.selector.kind === "latest") ||
    profile.definition.services.some(
      (item) => item.selector.kind === "latest",
    ) ||
    profile.definition.browser?.selector.kind === "latest"
  );
}

export function publicReadiness(
  profile: EnvironmentProfile,
  now: number,
): EnvironmentProfile {
  // The server owns the single admission decision: the last verified release
  // stays usable while a candidate prepares or after it failed.
  if (profile.admission) {
    return {...profile, status: profile.admission.state === "admitted" ? "ready" : profile.admission.state === "rejected" ? "failed" : "preparing"};
  }
  if (profile.status !== "ready") return profile;
  const ready = profile.ready;
  const desired = profile.desired;
  const expires =
    hasLatest(profile) &&
    (!ready?.valid_until ||
      !Number.isFinite(Date.parse(ready.valid_until)) ||
      now >= Date.parse(ready.valid_until));
  if (
    !ready?.workspace_image ||
    !desired ||
    ready.environment_fingerprint !== desired.environment_fingerprint ||
    expires
  ) {
    return { ...profile, status: "preparing" };
  }
  return profile;
}


function boundedRequest<T>(request: (signal: AbortSignal) => Promise<T>): Promise<T> {
  const controller = new AbortController();
  let timer: ReturnType<typeof window.setTimeout>;
  const timeout = new Promise<never>((_, reject) => {
    timer = window.setTimeout(() => {
      controller.abort();
      reject(new Error("Profile request timed out."));
    }, 5000);
  });
  return Promise.race([request(controller.signal), timeout]).finally(() => window.clearTimeout(timer));
}
