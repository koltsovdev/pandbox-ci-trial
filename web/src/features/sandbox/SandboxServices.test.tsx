// @vitest-environment jsdom
import "@testing-library/jest-dom/vitest";
import { cleanup, fireEvent, render, screen, within } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { api, type SessionService } from "../../api";
import { SandboxServices, serviceStartLabel } from "./SandboxServices";

afterEach(() => { cleanup(); vi.restoreAllMocks(); });

const mongo = (extra: Partial<SessionService>): SessionService =>
  ({ id: "mongo", version: "8.0.29", image: "docker.io/library/mongo@sha256:1", connection: "mongodb://mongo:27017", state: "ready", ...extra });
const exited = { stage: "exited", reason_code: "service_exited", exit_code: 1, observed_at: "2026-12-07T04:00:00Z",
  message: 'MongoDB 8.0.29 exited during startup with code 1: {"msg":"Fatal assertion"}' } as const;

it("keeps the image fact and the start fact apart", () => {
  expect(serviceStartLabel(exited)).toBe("Image available; last start failed, exit 1");
  expect(serviceStartLabel({ ...exited, stage: "not_started", reason_code: "service_image_unavailable", exit_code: undefined }))
    .toBe("Image download failed; no start attempted");
  expect(serviceStartLabel({ ...exited, stage: "not_started", reason_code: "image_platform_mismatch", exit_code: undefined }))
    .toBe("Image cannot be used on this platform; no start attempted");
  expect(serviceStartLabel({ ...exited, stage: "not_ready", reason_code: "service_health_timeout", exit_code: undefined }))
    .toBe("Image available; last start did not become ready");
  expect(serviceStartLabel({ ...exited, stage: "not_started", reason_code: "service_start_budget_exhausted", exit_code: undefined }))
    .toBe("Not started: the sandbox's time for services ran out");
  // At the services' cutoff a start is not claimed: it may not be known.
  expect(serviceStartLabel({ ...exited, stage: "not_ready", reason_code: "service_start_budget_exhausted", exit_code: undefined }))
    .toBe("Image available; not ready before the sandbox's time for services ran out");
});

it("shows a service that exited at start as unavailable, with its cause and Retry", () => {
  const retry = vi.spyOn(api, "retrySessionService").mockResolvedValue({} as never);
  render(<SandboxServices sandbox={{ id: "sandbox", services: [mongo({ state: "degraded", start_failure: exited }), { ...mongo({}), id: "redis", version: "7.4.6" }] }} />);
  const services = screen.getByRole("region", { name: "Sandbox services" });
  const [first, second] = within(services).getAllByText(/·/, { selector: "p" });
  expect(first).toHaveTextContent("MongoDB 8.0.29 · Unavailable");
  expect(first).toHaveTextContent("Image available; last start failed, exit 1");
  expect(first).toHaveTextContent('exited during startup with code 1: {"msg":"Fatal assertion"}');
  expect(second).toHaveTextContent("7.4.6 · Running");
  expect(within(second).queryByRole("button")).toBeNull();
  fireEvent.click(within(first).getByRole("button", { name: "Retry service" }));
  expect(retry).toHaveBeenCalledWith("sandbox", "mongo");
});

it("keeps the last failure visible while a retry runs, without a second Retry", () => {
  render(<SandboxServices sandbox={{ id: "sandbox", services: [mongo({ state: "recovering", start_failure: exited })] }} />);
  const service = screen.getByText(/·/, { selector: "p" });
  expect(service).toHaveTextContent("MongoDB 8.0.29 · Retrying");
  expect(service).toHaveTextContent("Previous attempt: Image available; last start failed, exit 1");
  expect(within(service).queryByRole("button")).toBeNull();
});

it("reports a failed retry request", async () => {
  vi.spyOn(api, "retrySessionService").mockRejectedValue(new Error("The sandbox is not ready."));
  render(<SandboxServices sandbox={{ id: "sandbox", services: [mongo({ state: "degraded", start_failure: exited })] }} />);
  fireEvent.click(screen.getByRole("button", { name: "Retry service" }));
  expect(await screen.findByRole("alert")).toHaveTextContent("The sandbox is not ready.");
});
