// @vitest-environment jsdom
import "@testing-library/jest-dom/vitest";
import { MantineProvider } from "@mantine/core";
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { api, type ExecutionOutputPolicy } from "./api";
import { ExecutionOutputStorage } from "./ExecutionOutputStorage";
import { DateTimeProvider } from "./ui/DateTime";

vi.mock("./api", () => ({ api: { executionOutputPolicy: vi.fn(), saveExecutionOutputPolicy: vi.fn() } }));
const GiB = 1024 ** 3;
// env="test" hides the animation but not its timer. A tooltip removed during its first frame leaves that timer running after the test.
const stillTooltips = { components: { Tooltip: { defaultProps: { transitionProps: { duration: 0 } } } } };
const policy: ExecutionOutputPolicy = { revision: 1, execution_output_storage_limit_bytes: GiB, effective_limit_bytes: GiB, retained_bytes: GiB / 4, usage_known: true, status: "applied" };
beforeEach(() => {
  vi.resetAllMocks();
  vi.stubGlobal("matchMedia", vi.fn().mockReturnValue({ matches: false, addEventListener: vi.fn(), removeEventListener: vi.fn() }));
  vi.mocked(api.executionOutputPolicy).mockResolvedValue({ policy });
});
afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

it("describes a measured zero with its time and ignores a time on unknown usage", async () => {
  const observedAt = "2026-11-17T14:15:00Z";
  const measured = { ...policy, retained_bytes: 0, usage_observed_at: observedAt };
  vi.mocked(api.executionOutputPolicy).mockResolvedValue({ policy: measured });
  render(<MantineProvider env="test" theme={stillTooltips}><DateTimeProvider timeZone="Pacific/Honolulu"><ExecutionOutputStorage /></DateTimeProvider></MantineProvider>);
  const input = screen.getByRole("spinbutton", { name: "Execution output limit" });
  const measurement = "Last measured: 2026-11-17 04:15:00 Pacific/Honolulu (UTC-10:00)";
  await waitFor(() => expect(input).toHaveAccessibleDescription(`Used 0 B of 1 GiB (0%) The oldest records are removed when the limit is reached. ${measurement}`));
  fireEvent.focus(input);
  expect(await screen.findByRole("tooltip")).toHaveTextContent(measurement);

  vi.mocked(api.executionOutputPolicy).mockResolvedValue({ policy: { ...measured, retained_bytes: 0, usage_known: false } });
  fireEvent.focus(window);
  await waitFor(() => expect(input).toHaveAccessibleDescription("Usage unknown The oldest records are removed when the limit is reached."));
  expect(screen.queryByRole("tooltip")).not.toBeInTheDocument();
});
it("loads the persisted quota, explains retention and saves an increase", async () => {
  render(<ExecutionOutputStorage />);
  const input = screen.getByLabelText("Execution output limit");
  await waitFor(() => expect(input).toHaveValue(1));
  expect(input).toHaveAccessibleDescription("Used 256 MiB of 1 GiB (25%) The oldest records are removed when the limit is reached.");
  vi.mocked(api.saveExecutionOutputPolicy).mockResolvedValue({ policy: { ...policy, revision: 2, execution_output_storage_limit_bytes: 2 * GiB, status: "applying" } });
  fireEvent.change(input, { target: { value: "2" } });
  fireEvent.click(screen.getByRole("button", { name: "Save" }));
  await waitFor(() => expect(api.saveExecutionOutputPolicy).toHaveBeenCalledWith(1, 2 * GiB));
  await waitFor(() => expect(screen.getByRole("status")).toHaveTextContent("Applying storage limit"));
});
it("warns before lowering and reports a rejected durable save", async () => {
  render(<ExecutionOutputStorage />);
  const input = screen.getByLabelText("Execution output limit");
  await waitFor(() => expect(input).toHaveValue(1));
  fireEvent.change(input, { target: { value: "0.5" } });
  expect(screen.getByText(/Lowering this limit/)).toBeInTheDocument();
  vi.mocked(api.saveExecutionOutputPolicy).mockRejectedValue(new Error("Storage settings changed; reload before saving"));
  fireEvent.click(screen.getByRole("button", { name: "Save" }));
  expect(await screen.findByRole("alert")).toHaveTextContent("Storage settings changed");
  expect(input).toHaveValue(0.5);
});
it("rejects zero, undersized and unrepresentable input without a request", async () => {
  render(<ExecutionOutputStorage />);
  const input = screen.getByLabelText("Execution output limit");
  await waitFor(() => expect(input).toHaveValue(1));
  for (const value of ["0", "-1", "0.001", "99999999999999999999"]) {
    fireEvent.change(input, { target: { value } });
    expect(screen.getByRole("button", { name: "Save" })).toBeDisabled();
  }
  expect(api.saveExecutionOutputPolicy).not.toHaveBeenCalled();
});

it("ignores an older GET after a confirmed Save", async () => {
  let poll: (() => void) | undefined;
  const interval = vi.spyOn(globalThis, "setInterval").mockImplementation(callback => { poll = callback as () => void; return 123 as unknown as ReturnType<typeof setInterval>; });
  try {
    render(<ExecutionOutputStorage />);
    const input = screen.getByLabelText("Execution output limit");
    await waitFor(() => expect(input).toHaveValue(1));
    vi.mocked(api.saveExecutionOutputPolicy).mockResolvedValue({ policy: { ...policy, revision: 2, execution_output_storage_limit_bytes: 2 * GiB } });
    fireEvent.change(input, { target: { value: "2" } }); fireEvent.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(screen.getByRole("status")).toHaveTextContent("Saved"));
    expect(screen.getByRole("status")).toHaveTextContent("Effective limit: 1 GiB.");
    await act(async () => { poll?.(); });
    expect(input).toHaveValue(2);
    fireEvent.change(input, { target: { value: "3" } }); fireEvent.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(api.saveExecutionOutputPolicy).toHaveBeenLastCalledWith(2, 3 * GiB));
  } finally { interval.mockRestore(); }
});

it("distinguishes failed capture from an unreachable runtime", async () => {
 vi.mocked(api.executionOutputPolicy).mockResolvedValue({ policy: { ...policy, status: "blocked", reason: "output_capture_unavailable" } });
 render(<ExecutionOutputStorage />);
 await waitFor(() => expect(screen.getByRole("status")).toHaveTextContent("Execution output storage needs recovery."));
 expect(screen.queryByText(/Waiting for retained Sandboxes/)).not.toBeInTheDocument();
});

it("shows retained usage without editing controls in read-only mode", async () => {
  render(<ExecutionOutputStorage readOnly />);
  expect(await screen.findByText("Retained usage: 0.250 GiB")).toBeVisible();
  expect(screen.queryByRole("spinbutton")).not.toBeInTheDocument();
});
