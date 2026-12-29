// @vitest-environment jsdom
import { cleanup, render, screen } from "@testing-library/react";
import { afterEach, describe, expect, it } from "vitest";
import type { EnvironmentProfile, PreparationQueue } from "../../api";
import { PreparationStatus } from "./PreparationStatus";

afterEach(cleanup);

describe("profile editor preparation status", () => {
  it.each([
    ["preparing", { state: "running", stage: "building", solving: true }, "Building environment"],
    ["preparing", { state: "running", stage: "building", solving: false }, "Preparing environment"],
    ["preparing", { state: "queued", stage: "sandbox_confirmation" }, "Waiting for sandbox confirmation"],
    ["preparing", { state: "running", stage: "verifying" }, "Verifying tools"],
    ["preparing", { state: "queued", stage: "service_images" }, "Preparing service images"],
    ["ready", undefined, "Environment ready"],
  ])("preserves the %s stage without a queue", (status, preparation, label) => {
    const profile = { status, preparation } as EnvironmentProfile;
    render(<PreparationStatus profile={profile} />);
    expect(screen.getByRole("status").textContent).toBe(label);
  });

  it.each([
    [0, "Installing tools"],
    [1, "Installing tools · 2/2 builders busy · 1 job waiting"],
  ])("names a running queue only while jobs wait (%i waiting)", (queued_count, label) => {
    const profile = { status: "preparing", preparation: { state: "running", stage: "installing" } } as EnvironmentProfile;
    const queue = { worker_state: "ready", active_count: 2, configured_concurrency: 2, queued_count } as PreparationQueue;
    render(<PreparationStatus profile={profile} queue={queue} />);
    expect(screen.getByRole("status").textContent).toBe(label);
  });

  it("distinguishes an explicitly unavailable worker from an omitted queue", () => {
    const profile = { status: "ready" } as EnvironmentProfile;
    const queue = { worker_state: "unavailable", reason: "Worker disconnected" } as PreparationQueue;
    render(<PreparationStatus profile={profile} queue={queue} />);
    expect(screen.getByRole("status").textContent).toBe("Builder unavailable · Worker disconnected");
  });
});
