// @vitest-environment jsdom
import "@testing-library/jest-dom/vitest";
import { act, cleanup, render, screen, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";

const captured = vi.hoisted(() => ({
  history: vi.fn(),
  chart: [] as Array<{ time: number; Processes: number | null }>,
}));

vi.mock("./api", async (loadOriginal) => {
  const original = await loadOriginal<typeof import("./api")>();
  return { ...original, api: { ...original.api, pidHistory: captured.history } };
});
vi.mock("./ProcessChart", () => ({
  ProcessChart: ({ data }: { data: typeof captured.chart }) => {
    captured.chart = data;
    return <div data-testid="process-chart" />;
  },
}));

import { SandboxView } from "./App";

const base = Date.parse("2026-09-15T12:00:00Z");
const sample = (seconds: number, current: number) => ({
  sandbox_id: "sandbox",
  container_id: "container",
  runtime_incarnation: "runtime",
  observed_at: new Date(base + seconds * 1_000).toISOString(),
  pids_current: current,
  pids_max: 512,
  pids_unlimited: false,
});
const props = {
  sandbox: {
    id: "sandbox", display_title: "Sandbox sandbox",
    status: "ready",
    capabilities: [],
    tools: [],
    created_at: new Date(base).toISOString(),
  },
  tabs: [],
  terminalLimit: 8,
  onOpen: () => undefined,
  onDelete: () => undefined,
  onSelect: () => undefined,
};

beforeEach(() => {
  captured.history.mockReset();
  captured.chart = [];
});
afterEach(() => {
  cleanup();
  vi.useRealTimers();
  vi.restoreAllMocks();
});

it("catches up durable history after a full workspace resync", async () => {
  const first = sample(0, 100);
  const peak = sample(30, 450);
  const latest = sample(60, 110);
  captured.history
    .mockResolvedValueOnce({ samples: [first], window_seconds: 10_800 })
    .mockResolvedValueOnce({
      samples: [first, peak, latest],
      window_seconds: 10_800,
    });
  vi.spyOn(Date, "now").mockReturnValue(base + 60_000);
  const view = render(
    <SandboxView
      {...props}
      historyRevision={1}
      latestPIDSample={first}
    />,
  );
  await waitFor(() =>
    expect(captured.chart.map((point) => point.Processes)).toContain(100),
  );
  view.rerender(
    <SandboxView
      {...props}
      historyRevision={2}
      latestPIDSample={latest}
    />,
  );
  await waitFor(() =>
    expect(captured.chart.map((point) => point.Processes)).toContain(450),
  );
  expect(captured.history).toHaveBeenCalledTimes(2);
});

it("does not let a healthy neighbor's metrics deadline renew a retired sample", async () => {
  const retired = sample(0, 100);
  captured.history.mockResolvedValue({ samples: [retired], window_seconds: 10_800 });
  const now = vi.spyOn(Date, "now").mockReturnValue(base + 1_000);
  const view = render(<SandboxView {...props} latestPIDSample={retired} metricsFreshUntil={performance.now() + 60_000} />);
  await waitFor(() => expect(captured.chart.map((point) => point.Processes)).toContain(100));
  // Four hours later the stream retired this Sandbox's sample while other
  // Sandboxes keep the shared metrics source fresh.
  now.mockReturnValue(base + 4 * 60 * 60 * 1_000);
  captured.chart = [];
  view.rerender(<SandboxView {...props} metricsFreshUntil={performance.now() + 60_000} />);
  expect(screen.getByText(/Stale · 240m ago/)).toBeVisible();
  expect(screen.getByText("No process samples are available yet.")).toBeVisible();
  expect(captured.chart).not.toContainEqual(expect.objectContaining({ Processes: 100 }));
});

it("keeps a confirmed quiet count current under the shared metrics deadline", async () => {
  const quiet = sample(0, 7);
  captured.history.mockResolvedValue({ samples: [quiet], window_seconds: 10_800 });
  vi.spyOn(Date, "now").mockReturnValue(base + 4 * 60 * 60 * 1_000);
  render(<SandboxView {...props} latestPIDSample={quiet} metricsFreshUntil={performance.now() + 60_000} />);
  await waitFor(() => expect(captured.history).toHaveBeenCalled());
  expect(screen.getByText(/Updated 240m ago/)).toBeVisible();
  expect(captured.chart).toContainEqual(expect.objectContaining({ time: base + 4 * 60 * 60 * 1_000, Processes: 7 }));
});

it("keeps a quiet PID sample fresh and avoids a history request at the 30 second cadence", async () => {
  const first = sample(0, 100);
  const second = sample(30, 110);
  captured.history.mockResolvedValue({ samples: [first], window_seconds: 10_800 });
  const now = vi.spyOn(Date, "now").mockReturnValue(base + 31_000);
  const view = render(<SandboxView {...props} latestPIDSample={first} />);
  await waitFor(() => expect(screen.getByText("Updated 31s ago")).toBeVisible());
  view.rerender(<SandboxView {...props} latestPIDSample={second} />);
  expect(captured.chart.map((point) => point.Processes)).toEqual([100, 110]);
  expect(captured.history).toHaveBeenCalledTimes(1);
  now.mockReturnValue(base + 76_000);
  view.rerender(<SandboxView {...props} latestPIDSample={second} />);
  expect(screen.getByText("Stale · 46s ago")).toBeVisible();
});

it("keeps a 30-second stream sample fresh until the server deadline", async () => {
  const first = sample(0, 100);
  captured.history.mockResolvedValue({ samples: [first], window_seconds: 10_800 });
  const now = vi.spyOn(Date, "now").mockReturnValue(base + 31_000);
  const elapsed = vi.spyOn(performance, "now").mockReturnValue(31_000);
  const streamProps = { latestPIDSample: first, metricsFreshUntil: 45_000 };
  const view = render(<SandboxView {...props} {...streamProps} />);
  await waitFor(() => expect(screen.getByText("Updated 31s ago")).toBeVisible());
  now.mockReturnValue(base + 45_000);
  elapsed.mockReturnValue(45_000);
  view.rerender(<SandboxView {...props} {...streamProps} />);
  expect(screen.getByText("Stale · 45s ago")).toBeVisible();
});

it("removes expired observations while retaining the stale summary", async () => {
  vi.useFakeTimers();
  vi.setSystemTime(base);
  const first = sample(0, 100);
  captured.history.mockResolvedValue({ samples: [first], window_seconds: 10_800 });
  render(<SandboxView {...props} latestPIDSample={first} />);
  await act(async () => {
    await Promise.resolve();
    await Promise.resolve();
  });
  expect(captured.chart.map((point) => point.Processes)).toContain(100);
  vi.setSystemTime(base + 4 * 60 * 60 * 1_000);
  await act(async () => {
    await vi.advanceTimersByTimeAsync(5_001);
  });
  expect(screen.getByText("No process samples are available yet.")).toBeVisible();
  expect(screen.getByText(/Stale · 240m ago/)).toBeVisible();
});
