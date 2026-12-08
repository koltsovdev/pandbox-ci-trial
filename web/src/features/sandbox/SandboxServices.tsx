import { useEffect, useState } from "react";
import { api, type ServiceStartFailure, type Session, type SessionService } from "../../api";
import { DateTime } from "../../ui/DateTime";
import { serviceName } from "../profiles/serviceImages";

// Services are optional: a sandbox opens without one that did not start, and
// the panel says what happened to its image and its start, separately.
const stateLabels: Record<string, string> = {
  preparing: "Starting",
  ready_at_start: "Running",
  ready: "Running",
  recovering: "Retrying",
  degraded: "Unavailable",
  deleting: "Deleting",
};

export function serviceStateLabel(service: Pick<SessionService, "state">): string {
  return stateLabels[service.state] ?? service.state;
}

// The image fact first, then the start fact: a service that exited had its
// image; one whose image failed was never started.
export function serviceStartLabel(failure: ServiceStartFailure): string {
  switch (failure.stage) {
    case "exited":
      return `Image available; last start failed${failure.exit_code === undefined ? "" : `, exit ${failure.exit_code}`}`;
    case "not_ready":
      return failure.reason_code === "service_start_budget_exhausted"
        ? "Image available; not ready before the sandbox's time for services ran out"
        : "Image available; last start did not become ready";
    default:
      switch (failure.reason_code) {
        case "service_image_unavailable": return "Image download failed; no start attempted";
        case "image_platform_mismatch": return "Image cannot be used on this platform; no start attempted";
        case "service_start_budget_exhausted": return "Not started: the sandbox's time for services ran out";
        default: return "No start attempted";
      }
  }
}

export function SandboxServices({ sandbox }: { sandbox: Pick<Session, "id" | "services"> }) {
  const [retryError, setRetryError] = useState("");
  useEffect(() => setRetryError(""), [sandbox.id]);
  if (!sandbox.services?.length) return null;
  return <section aria-label="Sandbox services">
    <h2>Services</h2>
    {sandbox.services.map(service => <p key={service.id} data-state={service.state}>
      <strong>{serviceName(service)}</strong> · {serviceStateLabel(service)}
      {service.start_failure && <>
        <br />
        <span>
          {service.state === "recovering" ? "Previous attempt: " : ""}
          {serviceStartLabel(service.start_failure)} · <DateTime value={service.start_failure.observed_at} style="date-time" seconds={false} />
        </span>
        <br />
        <small>{service.start_failure.message}</small>
      </>}
      <br />
      <code>{service.connection}</code>
      {service.state === "degraded" && <>
        <br />
        <button type="button" onClick={() => {
          setRetryError("");
          void api.retrySessionService(sandbox.id, service.id).catch(error =>
            setRetryError(error instanceof Error ? error.message : "Service retry failed"));
        }}>Retry service</button>
      </>}
    </p>)}
    {retryError && <p role="alert">{retryError}</p>}
  </section>;
}
