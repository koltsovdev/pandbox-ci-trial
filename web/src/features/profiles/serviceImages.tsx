import { useId, type ReactNode } from "react";
import type { EnvironmentProfile, ServiceImageStatus, ServiceStartMark } from "../../api";
import { Button } from "../../ui/Button";
import { DateTime } from "../../ui/DateTime";
import { metadata, profileComponentName } from "../new-sandbox/components";

export function serviceName(image: Pick<ServiceImageStatus, "id" | "version">) {
  return [profileComponentName(metadata(image.id, "services")), image.version].filter(Boolean).join(" ");
}

// A Ready profile says nothing about a service while all is fine or nothing
// is known: an unknown state is the builder panel's one status, and a start
// that succeeded or was not checked needs nothing. A collapsed row carries a
// line only for what needs attention, with its cause and its action: the
// viewer's recorded failed start first, else the image's own problem. A
// download in the background is named in the expanded detail only. Display
// only: the profile stays Ready and nothing here retries or starts.
const imageCheck = "service_image_inspection_failed";
const registryWait = "service_registry_wait";
const platformMismatch = "image_platform_mismatch";
const credentialCodes = new Set(["registry_credentials_invalid", "registry_credentials_missing"]);

const inBackground = (image: ServiceImageStatus) => image.state === "pulling" || image.state === "waiting_for_download"
  || (image.state === "waiting" && image.reason_code === registryWait);
const ownProblem = (image: ServiceImageStatus) => image.state === "blocked"
  || (image.state === "waiting" && image.reason_code !== registryWait);
const failedStart = (image: ServiceImageStatus) => image.last_start?.outcome === "failed" ? image.last_start : undefined;
const sentence = (text: string) => /[.!?]$/.test(text) ? text : `${text}.`;
const time = (value?: string) => value && <DateTime value={value} style="time" seconds={false} showZone={false} />;

const notStartedCauses: Record<string, string> = {
  service_image_unavailable: ", because its image could not be downloaded",
  [platformMismatch]: ", because its image is for another platform",
  service_start_budget_exhausted: ", because the sandbox ran out of time for services",
  // Retry could not read the recorded container and kept it; it may be running.
  service_check_failed: "; the existing container was kept",
};

// The mark is the newest recorded outcome among the viewer's sandboxes, from a
// first start or a Retry, so the line names no particular sandbox.
function startFailure(mark: ServiceStartMark): { what: string; tail?: string } {
  switch (mark.stage) {
    case "exited": return { what: mark.exit_code === undefined ? "exited" : `exited with code ${mark.exit_code}` };
    case "not_ready": return { what: mark.reason_code === "service_observation_failed"
      ? "could not be confirmed ready" : "did not become ready in time" };
  }
  return { what: mark.reason_code === "service_check_failed" ? "could not be checked on retry" : "was not started",
    tail: notStartedCauses[mark.reason_code ?? ""] };
}

function StartNotice({ image, mark }: { image: ServiceImageStatus; mark: ServiceStartMark }) {
  const { what, tail } = startFailure(mark);
  return <>{serviceName(image)} {what} in your sandbox
    {mark.at && <> on <DateTime value={mark.at} style="date-time" seconds={false} showZone={false} /></>}
    {tail}. Retry the service in that sandbox, or edit the profile to change the version for new sandboxes.</>;
}

function imageProblem(image: ServiceImageStatus): { notice: ReactNode; edit?: boolean } {
  const name = serviceName(image);
  if (image.state === "blocked") {
    const reason = sentence(image.reason?.trim() || "The service image cannot be used.");
    if (image.reason_code === platformMismatch)
      return { notice: `${name}: image cannot be used. ${reason} Choose another version for new sandboxes.`, edit: true };
    // Only refused credentials have a known remedy; any other block shows the builder's reason alone.
    return { notice: `${name}: image download blocked. ${reason}${credentialCodes.has(image.reason_code ?? "")
      ? " This is fixed in the installation, not in the profile." : ""}` };
  }
  const what = image.reason_code === imageCheck ? "image check failed" : "image download failed";
  return { notice: <>{name}: {what}.{image.next_attempt_at && <> Retrying at {time(image.next_attempt_at)}.</>} You can still open a sandbox.</> };
}

type Notice = { image: ServiceImageStatus; tone: "failed" | "warning"; kind: "start" | "image"; notice: ReactNode; edit?: boolean; index: number };

// The collapsed row: at most one line per service, in the order of the profile.
export function ServiceNotices({ profile, onEdit }: { profile: EnvironmentProfile; onEdit: () => void }) {
  const id = useId();
  const notices = (profile.service_images ?? []).flatMap((image, index): Notice[] => {
    const mark = failedStart(image);
    if (mark) return [{ image, tone: "failed", kind: "start", notice: <StartNotice image={image} mark={mark} />, edit: true, index }];
    if (ownProblem(image)) return [{ image, tone: "warning", kind: "image", ...imageProblem(image), index }];
    return [];
  });
  if (!notices.length) return null;
  return <ul className="profile-service-notices" aria-label={`${profile.name}: services needing attention`}>
    {notices.map(({ image, tone, kind, notice, edit, index }) => <li key={image.id} data-service={image.id} data-tone={tone} data-kind={kind}>
      <span id={`${id}-${index}`}>{notice}</span>
      {edit && <Button appearance="list" variant="link" aria-describedby={`${id}-${index}`} onClick={onEdit}>Edit profile</Button>}
    </li>)}
  </ul>;
}

function imageDetail(image: ServiceImageStatus): ReactNode {
  const reason = image.reason?.trim();
  const next = image.next_attempt_at;
  switch (image.state) {
    case "pulling": return "downloading image";
    case "waiting_for_download": return "waiting for another image download";
    case "blocked": return [image.reason_code === platformMismatch ? "image cannot be used" : "image download blocked", reason].filter(Boolean).join(" · ");
  }
  if (image.reason_code === registryWait) return <>image download postponed{next && <> until {time(next)}</>}; the registry asked to wait</>;
  return <>{[image.reason_code === imageCheck ? "image check failed" : "image download failed", reason].filter(Boolean).join(" · ")}
    {next && <> · Next try at {time(next)}</>}</>;
}

// The expanded row names every service image that is downloading, waiting or
// has its own problem, in a neutral tone; an available or unknown one stays out.
export function ServiceImageDetails({ profile }: { profile: EnvironmentProfile }) {
  const images = (profile.service_images ?? []).filter(image => inBackground(image) || ownProblem(image));
  if (!images.length) return null;
  return <ul className="profile-service-images" aria-label={`${profile.name}: service images`}>
    {images.map(image => <li key={image.id} data-service={image.id} data-state={image.state}>{serviceName(image)}: {imageDetail(image)}</li>)}
  </ul>;
}

export function serviceActivityLabel(images: ServiceImageStatus[] = []): string | null {
  const unique = [...new Map(images.map(image => [image.image, image])).values()];
  const count = (state: ServiceImageStatus["state"]) => unique.filter(image => image.state === state).length;
  const pulling = unique.filter(image => image.state === "pulling").map(serviceName);
  const parts = [
    ...pulling.map(name => `Downloading ${name}`),
    count("waiting_for_download") && `${count("waiting_for_download")} waiting for download`,
    count("waiting") && `${count("waiting")} waiting to retry`,
    count("blocked") && `${count("blocked")} blocked`,
  ].filter(Boolean);
  return parts.length ? `Service images · ${parts.join(" · ")}` : null;
}
