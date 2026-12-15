import type { EnvironmentProfile, PreparationQueue, PreparationQueueItem } from "../../api";
import { DateTime } from "../../ui/DateTime";
import { Disclosure, DisclosureIndicator } from "../../ui/Disclosure";
import { SettingsGroup } from "../../ui/SettingsGroup";
import { SettingsRow } from "../../ui/SettingsRow";
import { metadata, profileComponentName } from "../new-sandbox/components";
import { preparationStageLabel, queueLabel } from "../new-sandbox/PreparationStatus";
import { serviceActivityLabel } from "./serviceImages";

const queueKinds = { tool: "Tool version", workspace_environment: "Profile environment", check: "Check" };
const queueStates = { active: "Active", queued: "Queued", retry: "Waiting to retry", blocked: "Paused" };
const jobNoun = (count: number) => count === 1 ? "job" : "jobs";
export const buildPosition = (position: number) => `${Math.max(0, position - 1)} ahead`;

function queueName(item: PreparationQueueItem, profiles: EnvironmentProfile[]) {
  if (item.component) return [profileComponentName(metadata(item.component, "tools")), item.version].filter(Boolean).join(" ");
  const names = profiles.filter(profile => item.profile_id ? profile.id === item.profile_id
    : item.build_key && profile.desired?.workspace_build_key === item.build_key).map(profile => profile.name).join(", ");
  return names || (item.kind === "workspace_environment" && item.build_key ? `Profile environment (${item.build_key.slice(0, 8)})` : "");
}

function activityLabel(item: PreparationQueueItem | undefined, profiles: EnvironmentProfile[]) {
  if (item?.stage === "claiming") return "Checking queue";
  if (item?.stage === "recovering") return "Recovering…";
  const name = item && queueName(item, profiles);
  const building = item?.stage === "building" || item?.stage === "building_and_publishing";
  return ["Builder busy", name && (building ? `Building ${name}` : name),
    preparationStageLabel(item?.stage) || (!name && "Preparing tools")].filter(Boolean).join(" · ");
}

function waitingSummary(queue: PreparationQueue, items: PreparationQueueItem[]) {
  if (queue.queue?.omitted) return `Waiting: ${queue.queued_count} ${jobNoun(queue.queued_count)}`;
  const waiting = Object.entries(queueKinds).flatMap(([kind, title]) => {
    const count = items.filter(item => item.kind === kind && item.state === "queued").length;
    return count ? [`${count} ${title.toLowerCase()}${count === 1 ? "" : "s"}`] : [];
  });
  return waiting.length ? `Waiting: ${waiting.join(" · ")}` : "No jobs ready to start";
}

// "blocked" covers a permanently failed unit and a healthy one behind a
// blocked builder; only the failed stage is a failure.
const queueStateLabel = (item: PreparationQueueItem) =>
  item.state === "blocked" && item.stage === "failed" ? "Failed" : queueStates[item.state];

function QueueRow({ item, profiles }: { item: PreparationQueueItem; profiles: EnvironmentProfile[] }) {
  const hint = [queueKinds[item.kind], queueStateLabel(item), item.kind === "check" && preparationStageLabel(item.stage),
    item.position && buildPosition(item.position)].filter(Boolean).join(" · ");
  return <SettingsRow label={queueName(item, profiles) || queueKinds[item.kind]}
    hint={<>{hint}{item.retry_at && item.state === "retry" &&
      <> · Next attempt at <DateTime value={item.retry_at} style="time" seconds={false} /></>}</>} />;
}

export function ProfilesQueue({ queue, profiles, now }: { queue?: PreparationQueue; profiles: EnvironmentProfile[]; now: number }) {
  const healthy = queue?.worker_state === "ready";
  const detail = queue?.worker_state !== "unavailable" ? queue?.queue : undefined;
  const current = healthy ? detail?.items.find(item => item.state === "active") : undefined;
  const elapsed = current?.started_at && current.stage !== "claiming" && current.stage !== "recovering"
    ? Math.max(0, Math.floor((now - Date.parse(current.started_at)) / 1000)) : NaN;
  const label = !healthy ? queueLabel(queue) : !detail ? "Queue details unavailable"
    : queue.active_count ? activityLabel(current, profiles) : "Builder free";
  const items = detail?.items.filter(item => item.state !== "active") ?? [];
  const more = Math.max(0, items.length - 3);
  const row = (item: PreparationQueueItem) => <QueueRow key={item.build_key || item.profile_id} item={item} profiles={profiles} />;
  // Service downloads run outside the builder slots; this line never changes them.
  const services = serviceActivityLabel(queue?.service_images);
  return <section className="profiles-queue-status" aria-label="Preparation queue" data-worker-state={queue?.worker_state ?? "unavailable"}>
    <p><span role="status">{label}</span>{Number.isFinite(elapsed) && <> · {elapsed >= 60 ? `${Math.floor(elapsed / 60)}m ` : ""}{elapsed % 60}s elapsed</>}</p>
    {services && <p className="profiles-queue-services">{services}</p>}
    {queue && detail && <>
      <p>{waitingSummary(queue, items)}</p>
      {items.length > 0 && <SettingsGroup>{items.slice(0, 3).map(row)}
        {more > 0 && <Disclosure summary={<SettingsRow as="summary" label={<DisclosureIndicator>{more} more {jobNoun(more)}</DisclosureIndicator>} />}>
          {items.slice(3).map(row)}
        </Disclosure>}
      </SettingsGroup>}
      {detail.omitted > 0 && <p>{detail.omitted} more {jobNoun(detail.omitted)} outside this list</p>}
    </>}
  </section>;
}
