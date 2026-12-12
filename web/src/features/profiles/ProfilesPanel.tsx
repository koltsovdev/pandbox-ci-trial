import { VisuallyHidden } from "@mantine/core";
import { useReducedMotion } from "@mantine/hooks";
import { useEffect, useId, useRef, useState, type ReactNode, type RefObject } from "react";
import type { EnvironmentProfile, PreparationQueue } from "../../api";
import { Button } from "../../ui/Button";
import { DateTime } from "../../ui/DateTime";
import { DisclosureTrigger } from "../../ui/Disclosure";
import { SettingsGroup } from "../../ui/SettingsGroup";
import { useAPIConnectionList } from "../api-connections/useAPIConnectionList";
import { EnvironmentSummary, startEditor, editorDirty, type Editor } from "../new-sandbox/ProfileEditor";
import { ProfileDialog } from "../new-sandbox/ProfileDialog";
import { preparationAction, preparationFailed, PreparationHelp, preparationReason, preparationStageLabel, PreparationStatus, ReleaseAttemptDetails, releaseAttempt, ReleaseStatus } from "../new-sandbox/PreparationStatus";
import { metadata, profileComponentName } from "../new-sandbox/components";
import { profileListOrder } from "../new-sandbox/profileOrdering";
import { useEnvironmentProfiles } from "../new-sandbox/useEnvironmentProfiles";
import { hasReleaseUpdate, preparationPercentage, updateLabels, updatedComponentVersions } from "./profileUpdate";
import { buildPosition, ProfilesQueue } from "./ProfilesQueue";
import { ServiceImageDetails, ServiceNotices } from "./serviceImages";
import "./profiles.css";

function useAnimatedProgress(percentage: number | null, identity?: string) {
  const reducedMotion = useReducedMotion();
  const displayed = useRef({ identity, value: percentage });
  const [animated, setAnimated] = useState(displayed.current);

  useEffect(() => {
    const from = displayed.current.identity === identity ? displayed.current.value : null;
    const draw = (value: number | null) => {
      if (displayed.current.identity === identity && displayed.current.value === value) return;
      displayed.current = { identity, value };
      setAnimated(displayed.current);
    };
    if (reducedMotion || from === null || percentage === null) {
      draw(percentage);
      return;
    }
    if (from === percentage) return;

    let frame: number;
    const start = performance.now();
    const animate = (now: number) => {
      const elapsed = Math.min((now - start) / 650, 1);
      draw(Math.round(from + (percentage - from) * (1 - (1 - elapsed) ** 3)));
      if (elapsed < 1) frame = requestAnimationFrame(animate);
    };
    frame = requestAnimationFrame(animate);
    return () => cancelAnimationFrame(frame);
  }, [percentage, identity, reducedMotion]);

  return percentage === null || reducedMotion || animated.identity !== identity ? percentage : animated.value ?? percentage;
}

const shortFailureLimit = 96;
const visibleUpdateChanges = 2;

function shortFailure(reason: string) {
  const text = reason.trim().replace(/\s+/g, " ");
  if (text.length <= shortFailureLimit) return text;
  const prefix = text.slice(0, shortFailureLimit - 1);
  const lastSpace = prefix.lastIndexOf(" ");
  return `${lastSpace > shortFailureLimit / 2 ? prefix.slice(0, lastSpace) : prefix}…`;
}

// PreparationProblem keeps Retry beside the reason and the help that follows it.
function PreparationProblem({ profile, id, text, retry, onEdit }: {
  profile: EnvironmentProfile;
  id: string;
  text: string;
  retry: ReactNode;
  onEdit: () => void;
}) {
  const help = id + "-help";
  return <div>
    <div className="profile-list-failure">
      <span id={id} role="status">{text}</span>
      {preparationAction(profile.preparation) && <Button appearance="list" variant="link" aria-describedby={`${id} ${help}`} onClick={onEdit}>Edit profile</Button>}
      {retry}
    </div>
    <PreparationHelp profile={profile} id={help} className="profile-update-summary" />
  </div>;
}

function ProfileRow({ profile, queue, onEdit, onRetry, titleRef }: {
  profile: EnvironmentProfile;
  queue?: PreparationQueue;
  onEdit: () => void;
  onRetry: () => void;
  titleRef?: RefObject<HTMLButtonElement | null>;
}) {
  const id = useId();
  const ownTitle = useRef<HTMLButtonElement>(null);
  const title = titleRef ?? ownTitle;
  const [expanded, setExpanded] = useState(false);
  const state = profile.preparation?.state;
  const ready = profile.status === "ready";
  const update = hasReleaseUpdate(profile)
    ? state && state !== "ready" ? state : profile.candidate?.state === "failed" ? "failed" : "queued"
    : undefined;
  const failed = !ready && (profile.status === "failed" || state === "failed");
  const preparing = !ready && !failed && state !== "blocked" && state !== "unknown" && state !== "ready";
  const active = update === "running" || (preparing && state !== "queued" && state !== "retry_wait");
  const tone = update === "running" ? "updating" : ready ? "ready" : failed ? "failed" : preparing ? "preparing" : "unavailable";
  const percentage = active ? preparationPercentage(profile.preparation) : null;
  const displayed = useAnimatedProgress(percentage, profile.preparation?.identity);
  const reason = preparationReason(profile.preparation) || profile.failure?.trim() || "Environment preparation could not be completed";
  const changes = update ? updatedComponentVersions(profile) : undefined;
  const target = profile.preparation?.desired_fingerprint ?? profile.desired?.environment_fingerprint;
  const preparation = profile.preparation;
  const waitingForImage = preparation?.stage === "queued" || preparation?.stage === "waiting_for_builder";
  const position = queue?.worker_state === "ready" && state === "queued" && waitingForImage && preparation?.profile_revision === profile.revision &&
    preparation.desired_fingerprint === profile.desired?.environment_fingerprint && profile.desired?.workspace_build_key
    ? queue.queue?.items.find(item => item.kind === "workspace_environment" && item.build_key === profile.desired?.workspace_build_key)?.position : undefined;
  const source = state === "retry_wait" ? preparation?.source : undefined;
  const status = source ? `Waiting for ${source}`
    : position ? `Queued, ${buildPosition(position)}`
    : preparation?.solving ? "Building environment"
    : update ? updateLabels[update]
    : ready ? "Ready" : failed ? shortFailure(reason)
    : !preparing ? "Not ready"
    : state === "queued" ? "Queued"
    : state === "retry_wait" ? "Waiting to retry preparation"
    : "Preparing";
  const waiting = state === "queued" && (waitingForImage ? "Waiting for environment image" : preparationStageLabel(preparation?.stage) || "Preparing environment");
  const rebuilding = changes?.length === 0 && !profile.candidate
    && Boolean(target && target !== profile.ready?.environment_fingerprint);
  const descriptions = (changes ?? []).map(change => {
    const name = profileComponentName(metadata(change.id, change.kind));
    switch (change.type) {
      case "added": return `Added ${name}`;
      case "removed": return `Removed ${name}`;
      case "settings": return `${name} settings changed`;
      case "version": return `${name} ${change.currentVersion} → ${change.targetVersion}`;
    }
  });
  const summary = descriptions.slice(0, visibleUpdateChanges);
  if (descriptions.length > summary.length) summary.push(`+${descriptions.length - summary.length} more`);
  if (update && (profile.candidate || changes?.some(change => change.type !== "version"))) summary.unshift("Profile edited");
  else if (summary.length) summary.unshift("New version");
  else if (rebuilding && !waiting) summary.push("Rebuilding environment");
  const statusID = id + "-state";
  const summaryID = summary.length ? id + "-update" : undefined;
  const waitingID = waiting ? id + "-waiting" : undefined;
  const pausedAttempt = update === "blocked" ? releaseAttempt(profile) : null;
  const pausedID = pausedAttempt && (pausedAttempt.reason || pausedAttempt.nextAttempt) ? id + "-paused" : undefined;
  const retry = profile.preparation?.can_retry && <Button appearance="list" variant="link" onClick={() => {
    title.current?.focus();
    onRetry();
  }}>Retry</Button>;
  // Retry never stands alone: a failed check or update shows its reason too,
  // also while Retry cools down or a requested Retry is pending.
  const problem = failed || Boolean(retry) || preparationFailed(preparation);
  const problemID = failed ? statusID : id + "-problem";
  const problemText = failed ? status : shortFailure(reason);
  const description = [statusID, pausedID, summaryID, waitingID, problem && !failed && problemID].filter(Boolean).join(" ");

  return <article className="profiles-item" aria-label={profile.name} data-tone={tone}
    data-update={update} data-progressing={active || undefined}>
    <div className="profile-list-row">
      <span className="profile-list-indicator" aria-hidden="true" />
      <div className="profile-list-content">
        <div className="profile-list-heading">
          <h3><DisclosureTrigger ref={title} className="profile-list-title"
            expanded={expanded} controls={id + "-details"} aria-describedby={description}
            onClick={() => setExpanded(!expanded)}>{profile.name}</DisclosureTrigger></h3>
          {profile.id === "default" && <span className="profile-system-mark">System</span>}
          {!failed && <span className="profile-list-state" hidden={ready && !update}>
            <span id={statusID} role={ready && !update ? undefined : "status"}>
              {status}
              {percentage !== null && <VisuallyHidden component="span">{` · ${percentage}%`}</VisuallyHidden>}
            </span>
            {displayed !== null && <span aria-hidden="true">{` · ${displayed}%`}</span>}
          </span>}
        </div>
        {pausedID && pausedAttempt && <div className="profile-update-attempt" id={pausedID}>
          <ReleaseAttemptDetails {...pausedAttempt} />
        </div>}
        {summaryID && <p className="profile-update-summary" id={summaryID}>{summary.join(" · ")}</p>}
        {waitingID && <p className="profile-update-summary" id={waitingID}>{waiting}</p>}
        {ready && <ServiceNotices profile={profile} onEdit={onEdit} />}
        {state === "retry_wait" && !problem && !(expanded && (update || source)) && preparation?.next_attempt_at &&
          <p className="profile-update-summary">{source ? "Next try at " : "Next attempt at "}<DateTime value={preparation.next_attempt_at} style="time" seconds={false} /></p>}
        {active && <progress className="profile-list-progress" aria-label={`${profile.name}: ${update ? "update" : "build"} progress`} max={100}
          value={displayed ?? undefined} aria-valuenow={percentage ?? undefined}
          aria-valuetext={percentage === null ? undefined : `${percentage}%`} />}
        {problem && <PreparationProblem profile={profile} id={problemID} text={problemText} retry={retry} onEdit={onEdit} />}
      </div>
    </div>
    <div className="profile-row-details" id={id + "-details"} hidden={!expanded}>
      {expanded && <div>
        {update && <h4 className="profile-components-label">Current release</h4>}
        <EnvironmentSummary definition={profile.definition} resolution={profile.ready ?? profile.desired} layout="profile-row"
          label={update ? "Current release components" : undefined} />
        {ready && <ServiceImageDetails profile={profile} />}
      </div>}
      <Button appearance="list" variant="inset-link" onClick={onEdit}>Edit</Button>
      {expanded && update && <ReleaseStatus profile={profile} details={{ changes: descriptions, rebuilding, attemptShown: Boolean(pausedID || problem) }} />}
      {expanded && ready && problem && problemText !== reason && <p className="profiles-release">{reason}</p>}
      {expanded && !ready && <div className="profile-row-preparation">
        {failed ? <p className="profiles-release">{reason}</p> : <PreparationStatus profile={profile} />}
      </div>}
    </div>
  </article>;
}

export function ProfilesPanel({onDirtyChange}: {onDirtyChange?: (dirty: boolean) => void}) {
  const connectionList = useAPIConnectionList();
  const [selectedID, setSelectedID] = useState("default");
  const data = useEnvironmentProfiles(true, selectedID, profile => { if (profile) setSelectedID(profile.id); });
  const [editor, setEditor] = useState<Editor | null>(null);
  const [saving, setSaving] = useState(false);
  const [savedProfile, setSavedProfile] = useState<Pick<EnvironmentProfile, "id" | "name"> | null>(null);
  const focusAfterCreate = useRef<string | null>(null);
  const createdTitle = useRef<HTMLButtonElement>(null);
  const createButton = useRef<HTMLButtonElement>(null);
  const restoreAfterDelete = useRef(false);
  const dirty = !!editor && editorDirty(editor);
  useEffect(() => {
    onDirtyChange?.(dirty);
    const unload = (event: BeforeUnloadEvent) => { event.preventDefault(); event.returnValue = ""; };
    if (dirty) window.addEventListener("beforeunload", unload);
    return () => { onDirtyChange?.(false); window.removeEventListener("beforeunload", unload); };
  }, [dirty, onDirtyChange]);
  const close = () => { setEditor(null); data.setError(""); };
  const current = data.profiles.find(profile => profile.id === editor?.base?.id);
  const profiles = profileListOrder(data.profiles);
  // Default stands apart from the user's profiles, which follow it by name.
  const system = profiles.filter(profile => profile.id === "default");
  const custom = profiles.filter(profile => profile.id !== "default");
  const row = (profile: EnvironmentProfile) => <ProfileRow key={profile.id} profile={profile} queue={data.queue}
    titleRef={profile.id === focusAfterCreate.current ? createdTitle : undefined}
    onEdit={() => { data.select(profile); setEditor(startEditor(profile, true)); }}
    onRetry={() => { void data.retry(profile); }} />;
  const notice =savedProfile && profiles.some(profile => profile.id === savedProfile.id) ? savedProfile.name : null;
  return <div className="profiles-settings">
    <div className="profiles-heading">
      <div><h2>Profiles</h2><p>Reusable environments for new sandboxes.</p></div>
      <Button ref={createButton} appearance="list" className="profiles-create" onClick={() => {
        setSavedProfile(null);
        setEditor(startEditor(data.profiles.find(profile => profile.id === "default")));
      }}>Create profile</Button>
    </div>
    {!editor && data.error && <p role="alert">{data.error}</p>}
    {notice && <p className="profiles-save-notice" role="status">{notice} saved. Environment preparation requested.</p>}
    {system.length > 0 && <SettingsGroup className="profiles-list profiles-system" role="group" aria-label="System profile">
      {system.map(row)}
    </SettingsGroup>}
    {(custom.length > 0 || !data.profiles.length) && <SettingsGroup className="profiles-list" role="group" aria-label="Your profiles">
      {custom.map(row)}
      {!data.profiles.length && !data.error && <p className="profiles-loading" role="status">Loading profiles…</p>}
    </SettingsGroup>}
    <ProfilesQueue queue={data.queue} profiles={profiles} now={data.queueNow} />
    <ProfileDialog editor={editor} onChange={setEditor} onClose={close} saving={saving} current={current}
      returnFocus={focusAfterCreate.current === null}
      onClosed={() => {
        if (focusAfterCreate.current !== null) {
          focusAfterCreate.current = null;
          (createdTitle.current ?? createButton.current)?.focus();
          return;
        }
        if (!restoreAfterDelete.current) return;
        restoreAfterDelete.current = false;
        createButton.current?.focus();
      }}
      connectionList={connectionList} error={data.error} onDeletingChange={setSaving}
      onReload={() => { if (current) { setEditor(startEditor(current, true)); data.setError(""); } }}
      onDelete={base => data.archive(base).then(() => {
        restoreAfterDelete.current = true;
        close();
      })}
      onDiscardCandidate={base => { setSaving(true); void data.discardCandidate(base).then(close).catch(() => {}).finally(() => setSaving(false)); }}
      onSave={() => {
        if (!editor) return;
        const creating = !editor.base || editor.created;
        setSaving(true);
        void data.saveEditor(editor, connectionList, setEditor).then(profile => {
          if (creating) {
            focusAfterCreate.current = profile.id;
            setSavedProfile({ id: profile.id, name: profile.name });
          }
          close();
        }).catch(() => {}).finally(() => setSaving(false));
      }} />
  </div>;
}
