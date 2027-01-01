// @vitest-environment jsdom
import "@testing-library/jest-dom/vitest";
import { cleanup, render, screen, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { api, type SandboxLimits, type SandboxPool } from "../../api";
import { invalidateIdentity, setAccessPhase } from "../auth/authContext";
import { PoolSummary } from "./PoolSummary";
import { SandboxResources } from "./SandboxResources";

beforeEach(() => { invalidateIdentity(); setAccessPhase("ready"); });
afterEach(() => { cleanup(); vi.restoreAllMocks(); });

it("shows saved limits instead of an error when the Manager reports no pool", async () => {
  vi.spyOn(api, "sandboxCount").mockResolvedValue({ used: 3, maximum: 32, ceiling: 100, revision: 0 });
  vi.spyOn(api, "sandboxLimits").mockResolvedValue({ settings: { revision: 0 }, capacity: null });
  render(<SandboxResources />);
  const region = screen.getByRole("region", { name: "Sandbox resources" });
  await waitFor(() => expect(region).toHaveTextContent("No CPU or memory limits are set."));
  expect(region).not.toHaveTextContent("Resource limits are unavailable");
  expect(region).not.toHaveTextContent("Shared limit active");
});

const gib = 2 ** 30;
const budget = {
  capacity: { nano_cpus: 8e9, memory_bytes: 16 * gib },
  reserved: { nano_cpus: 2e9, memory_bytes: 3.2 * gib },
  budget: { nano_cpus: 6e9, memory_bytes: 12.8 * gib },
};
const pool: SandboxPool = {
  state: "active", outcome: "protected", budget, applied: budget.budget,
  sandbox: { nano_cpus: 6e9, memory_bytes: 6.4 * gib }, usage: { nano_cpus: 3.13e9, memory_bytes: 10.8 * gib },
  containers: { sandboxes: 1, services: 2, preparation: 0, outside: 3 },
};
const automatic: SandboxLimits = { settings: { revision: 0 }, capacity: null, pool };
const summary = (limits: SandboxLimits) => render(<PoolSummary limits={limits} />).container;
// The whole share printed after each bar, in the bar's own row.
const percents = (text: HTMLElement) => [...text.querySelectorAll("meter")].map(meter => meter.nextElementSibling?.textContent);

it("shows pool CPU with the table's precision and memory in GiB", () => {
  const text = summary(automatic);
  expect(text).toHaveTextContent("3.13 of 6 vCPU");
  expect(text).toHaveTextContent("10.8 of 12.8 GiB");
  expect(percents(text)).toEqual(["52%", "84%"]);
  expect(text).toHaveTextContent("Docker capacity8 vCPU · 16 GiB");
  expect(text).toHaveTextContent("Running now · 1 sandbox, 2 services, 0 tool preparations.");
});

it("rounds each share of the applied pool from the raw amounts", () => {
  // 1.47 of 6 vCPU is 24.5%; 1 byte above half of the memory is still 50%.
  const usage = { nano_cpus: 1.47e9, memory_bytes: 6.4 * gib + 1 };
  const text = summary({ ...automatic, pool: { ...pool, usage } });
  expect(text).toHaveTextContent("1.47 of 6 vCPU");
  expect(percents(text)).toEqual(["25%", "50%"]);
});

it("names the limit when usage is unavailable", () => {
  const text = summary({ ...automatic, pool: { ...pool, usage: undefined } });
  expect(text).toHaveTextContent("Usage unavailable (limit 6 vCPU)");
  expect(text).toHaveTextContent("Usage unavailable (limit 12.8 GiB)");
  expect(text.querySelector("meter")).toBeNull();
  expect(text).not.toHaveTextContent("%");
});

it("reports lower CPU limits only from cpu_update_pending", () => {
  const lower = { ...pool, sandbox: { nano_cpus: 1e9, memory_bytes: 6.4 * gib } };
  expect(summary({ ...automatic, pool: lower })).toHaveTextContent("One sandbox can use all available CPU");
  cleanup();
  expect(summary({ ...automatic, pool: { ...pool, cpu_update_pending: true } })).toHaveTextContent("Some sandboxes may still have a lower CPU limit.");
});

it("says that each new sandbox gets half of the shared memory, whatever was saved before the pool", () => {
  // Nothing saved, less than half, more than half and more than the whole pool.
  for (const settings of [{ revision: 0 }, { revision: 4, cpu_percent: 10, memory_gb: 2 },
    { revision: 4, cpu_percent: 50, memory_gb: 8 }, { revision: 4, cpu_percent: 100, memory_gb: 22 }]) {
    const text = summary({ settings, capacity: null, pool });
    expect(text).toHaveTextContent("Memory limit for each new sandbox6.4 GiB");
    expect(text).toHaveTextContent("Each new sandbox gets half of the memory for all sandboxes. Existing sandboxes keep the memory limit they were created with.");
    expect(text).not.toHaveTextContent("earlier setting");
    // Only the pool's current shares, never the CPU percent saved before it.
    expect(percents(text)).toEqual(["52%", "84%"]);
    if ("cpu_percent" in settings) expect(text).not.toHaveTextContent(`${settings.cpu_percent}%`);
    cleanup();
  }
});

it("counts the Mac's cores and Docker's vCPUs in the singular and plural", () => {
  const mac = { ...pool, budget: { ...budget, host_physical_cpus: 1 } };
  expect(summary({ ...automatic, pool: mac })).toHaveTextContent("the Mac’s 1 physical core and Docker’s 8 vCPUs");
});

it("shows the saved limits of new sandboxes without a pool, with or without the Docker capacity", () => {
  const saved = { revision: 2, cpu_percent: 50, memory_gb: 8 };
  const known = summary({ settings: saved, capacity: { cpus: 8, memory_bytes: 16 * gib, observed_at: "2026-12-18T10:00:00Z" } });
  expect(known).toHaveTextContent("CPU limit for each new sandbox4 vCPU (50% of Docker’s 8 vCPUs)");
  expect(known).toHaveTextContent("Memory limit for each new sandbox8 GiB");
  expect(known).toHaveTextContent("Existing sandboxes keep the limits they were created with.");
  cleanup();
  expect(summary({ settings: saved, capacity: null })).toHaveTextContent(
    "50% of Docker’s CPUs. The vCPU count is known once Docker reports its capacity.");
  cleanup();
  const unavailable = summary({ settings: { revision: 0 }, capacity: null,
    pool: { state: "unavailable", outcome: "unavailable", reason: "cgroup_v1" } });
  expect(unavailable).toHaveTextContent("No shared limit. Docker needs cgroup v2.");
  expect(unavailable).toHaveTextContent("No CPU or memory limits are set. New sandboxes can use all of Docker’s CPU and memory.");
  expect(unavailable).not.toHaveTextContent("API");
});
