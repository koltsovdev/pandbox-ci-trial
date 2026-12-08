import type { EnvironmentProfile, EnvironmentResolution, PreparationQueue } from "../../api";
import { DateTime, formatDateTime, useDateTime } from "../../ui/DateTime";

const stages: Record<string, string> = {
  resolving_versions: "Resolving component versions",
  freezing_inputs: "Freezing component versions",
  queued: "Queued",
  waiting_for_builder: "Queued",
  waiting_for_tools: "Waiting for tools",
  waiting_for_verifier: "Waiting to verify tools",
  installing: "Installing tools",
  dependency_check: "Checking image storage",
  building: "Building environment",
  materializing: "Loading the environment image",
  workspace_verification: "Verifying environment",
  verifying: "Verifying tools",
  service_images: "Preparing service images",
  sandbox_confirmation: "Preparing services and checking the sandbox",
  ready: "Environment ready",
};
export function preparationStageLabel(stage?: string): string | undefined {
  if (stage === "claimed") return "Checking image storage";
  if (stage === "building" || stage === "building_and_publishing") return "Building image";
  if (stage === "materializing") return "Loading image";
  return stage ? stages[stage] : undefined;
}
export function preparationLabel(profile: EnvironmentProfile, timeZone: string | null = null): string {
  if (profile.status === "ready") return "Environment ready";
  const p = profile.preparation;
  if (!p) return profile.status === "failed"
    ? profile.failure || "Environment preparation failed"
    : "Preparing environment";
  if (p.state === "blocked") return `Preparation paused · ${p.reason || "A build dependency is unavailable"}`;
  if (p.state === "unknown") return `Builder unavailable · ${p.reason || "Checking preparation state"}`;
  if (p.state === "failed") return p.reason || "Environment preparation could not be completed";
  if (p.state === "retry_wait") {
    if (p.source) {
      const next = p.next_attempt_at ? ` Next try at ${formatDateTime(p.next_attempt_at, timeZone, { style: "time", seconds: false })}.` : "";
      return `Waiting for ${p.source}.${next}`;
    }
    return `Waiting to retry preparation${p.reason ? ` · ${p.reason}` : ""}`;
  }
  if (p.stage === "building" || p.stage === "building_and_publishing") return p.solving ? "Building environment" : "Preparing environment";
  if (p.stage === "sandbox_confirmation" && p.state === "queued") return "Waiting for sandbox confirmation";
  return stages[p.stage] || "Preparing environment";
}
export function queueLabel(queue?: PreparationQueue): string {
  if (!queue || queue.worker_state === "unavailable") return `Builder unavailable · ${queue?.reason || "Checking preparation state"}`;
  if (queue.worker_state === "blocked") return `Preparation paused · ${queue.reason || "A build dependency is unavailable"}`;
  return `${queue.active_count}/${queue.configured_concurrency} builders busy · ${queue.queued_count} ${queue.queued_count === 1 ? "job" : "jobs"} waiting`;
}
export function PreparationStatus({ profile, queue, id }: { profile: EnvironmentProfile; queue?: PreparationQueue; id?: string }) {
  const { timeZone } = useDateTime();
  const label = preparationLabel(profile, timeZone);
  const terminal = ["failed", "blocked", "unknown", "retry_wait"].includes(profile.preparation?.state ?? "") || profile.status === "failed";
  const text = terminal || !queue ? label : queue.worker_state === "ready" ? `${label} · ${queueLabel(queue)}` : queueLabel(queue);
  return <span id={id} role="status" aria-live="polite" aria-atomic="true">{text}</span>;
}
function componentVersions(resolution?: EnvironmentResolution): string {
  if (!resolution) return "";
  const items = [...resolution.tools, ...resolution.services].map((item) => `${item.id} ${item.version}`);
  if (resolution.browser) items.push(`${resolution.browser.id} ${resolution.browser.version}`);
  return items.join(", ");
}
// releaseLabel describes a candidate that has not replaced the running release:
// Sandboxes keep starting from the last verified release until a candidate passes.
export function releaseLabel(profile: EnvironmentProfile, timeZone: string | null = null): string | null {
  const ready = profile.ready;
  const p = profile.preparation;
  if (profile.status !== "ready" || !ready || !p || p.state === "ready" || !p.desired_fingerprint) return null;
  if (p.desired_fingerprint === ready.environment_fingerprint) {
    return p.stage === "sandbox_confirmation" ? preparationLabel({ ...profile, status: "preparing" }, timeZone) : null;
  }
  const running = `Running on release ${ready.environment_fingerprint.slice(0, 8)}${ready.tools.length || ready.services.length ? ` (${componentVersions(ready)})` : ""}`;
  const desired = profile.desired?.environment_fingerprint === p.desired_fingerprint ? profile.desired : undefined;
  const candidate = `New release ${p.desired_fingerprint.slice(0, 8)}${desired ? ` (${componentVersions(desired)})` : ""}`;
  if (p.state === "failed") {
    const next = p.next_attempt_at ? ` Next attempt at ${formatDateTime(p.next_attempt_at, timeZone, { style: "time", seconds: false })}.` : "";
    return `${running}. ${candidate} did not pass: ${p.reason || "verification failed"}.${next}`;
  }
  const stage = preparationLabel({ ...profile, status: "preparing" }, timeZone);
  return `${running}. ${candidate}: ${stage.charAt(0).toLowerCase()}${stage.slice(1)}${stage.endsWith(".") ? "" : "."}`;
}
export function releaseAttempt(profile: EnvironmentProfile) {
  return {
    reason: profile.preparation?.reason || profile.candidate?.reason || profile.failure,
    nextAttempt: profile.preparation?.next_attempt_at ?? profile.admission?.next_attempt_at,
  };
}

export function ReleaseAttemptDetails({ reason, nextAttempt, source }: ReturnType<typeof releaseAttempt> & { source?: string }) {
  return <>
    {reason && <p>{reason}</p>}
    {nextAttempt && <p>{source ? "Next try at " : "Next attempt at "}<DateTime value={nextAttempt} style="time" seconds={false} />.</p>}
  </>;
}

export function ReleaseStatus({ profile, details }: {
  profile: EnvironmentProfile;
  details?: { changes: string[]; rebuilding: boolean; attemptShown?: boolean };
}) {
  const { timeZone } = useDateTime();
  if (details) {
    const preparation = profile.preparation;
    const current = profile.ready?.environment_fingerprint;
    const target = preparation?.desired_fingerprint ?? profile.desired?.environment_fingerprint;
    const waitingForBuilder = preparation?.state === "queued"
      && (preparation.stage === "queued" || preparation.stage === "waiting_for_builder");
    const attempt = releaseAttempt(profile);
    const reason = attempt.reason
      || (!preparation?.source && (!details.rebuilding || preparation?.state !== "running")
        ? waitingForBuilder ? "Waiting for a builder slot." : preparationLabel({ ...profile, status: "preparing" })
        : null);
    return <div className="profile-update-details">
      {details.rebuilding && <p>Tool versions are unchanged.</p>}
      {!details.attemptShown && <ReleaseAttemptDetails reason={reason ?? undefined} nextAttempt={attempt.nextAttempt} source={preparation?.source} />}
      {details.changes.length > 2 && <ul aria-label="All component changes">{details.changes.map(change => <li key={change}>{change}</li>)}</ul>}
      {(current || target) && <dl>
        {current && <div><dt>Current build</dt><dd>{current.slice(0, 8)}</dd></div>}
        {target && target !== current && <div><dt>Target build</dt><dd>{target.slice(0, 8)}</dd></div>}
      </dl>}
    </div>;
  }
  const label = releaseLabel(profile, timeZone);
  return label ? <p className="profiles-release" role="status" aria-live="polite">{label}</p> : null;
}
