import type { EnvironmentProfile, EnvironmentResolution, Preparation, PreparationQueue } from "../../api";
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
  // A running queue only explains the wait when other jobs are ahead.
  const text = terminal || !queue || (queue.worker_state === "ready" && !queue.queued_count) ? label
    : queue.worker_state === "ready" ? `${label} · ${queueLabel(queue)}` : queueLabel(queue);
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

// Codes where the version lookup itself is refused or unusable. A pinned
// version needs no lookup, so pinning one is what the owner can do.
const pinVersionCodes = new Set(["invalid_metadata", "unsupported_platform", "catalog_incomplete", "upstream_denied"]);
// Codes where the chosen version itself cannot be used.
const otherVersionCodes = new Set(["service_identity_incomplete", "invalid_version_selector"]);

// preparationReason names the component, unless the reason already starts with it.
export function preparationReason(preparation?: Preparation): string | undefined {
  const reason = preparation?.reason?.trim();
  const component = preparation?.component?.trim();
  if (!reason || !component || reason.startsWith(component)) return reason || undefined;
  return `${component}: ${reason}`;
}

// preparationAction is what the owner can do in Edit profile. Other failures
// are retried by Pandbox or by Retry. A version that is already pinned can
// only be replaced.
export function preparationAction(preparation?: Preparation): string | undefined {
  const code = preparation?.reason_code ?? "";
  if (otherVersionCodes.has(code) || pinVersionCodes.has(code) && preparation?.selector_kind === "exact") {
    return "Edit the profile to choose another version.";
  }
  if (!pinVersionCodes.has(code)) return undefined;
  const component = preparation?.component?.trim();
  return `Pin a ${component ? `${component} ` : ""}version to skip this check.`;
}

// preparationFailed: the last attempt failed. The server retries some failures
// on its own (retry_wait) and keeps failed_at while it waits.
export function preparationFailed(preparation?: Preparation): boolean {
  return preparation?.state === "failed" || preparation?.state === "retry_wait" && Boolean(preparation.failed_at);
}

// PreparationHelp follows a preparation failure: whether sandboxes still start
// from the current release, what the owner can do, and when Pandbox or Retry
// can try again.
export function PreparationHelp({ profile, id, className }: { profile: EnvironmentProfile; id?: string; className?: string }) {
  const preparation = profile.preparation;
  const action = preparationAction(preparation);
  const admitted = profile.admission?.state === "admitted";
  const next = preparation?.next_attempt_at;
  const failedAt = preparation?.failed_at;
  const retryAt = !preparation?.can_retry && preparation?.retry_available_at;
  const cooling = retryAt && Date.parse(retryAt) > Date.now() ? retryAt : undefined;
  const attempt = preparation?.attempt ?? 0;
  if (!admitted && !action && !next && !failedAt && !cooling) return null;
  return <p id={id} className={className}>
    {[admitted && "Sandboxes still start from the current release.", action].filter(Boolean).join(" ")}
    {next ? <> {attempt > 1 && `${attempt} attempts failed. `}Next attempt at <DateTime value={next} style="time" seconds={false} />.</>
      : failedAt && <> {attempt > 1 ? `${attempt} attempts failed, the last at ` : "Failed "}<DateTime value={failedAt} seconds={false} />.
        {preparation?.state === "retry_wait" && " Trying again now."}</>}
    {cooling && <> Retry available at <DateTime value={cooling} style="time" seconds={false} />.</>}
  </p>;
}
