// @vitest-environment jsdom
import "@testing-library/jest-dom/vitest";
import { MantineProvider } from "@mantine/core";
import { cleanup, fireEvent, render as renderComponent, screen, waitFor } from "@testing-library/react";
import type { ReactElement } from "react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { api, type ConversationHistorySettings } from "./api";
import { ConversationHistoryStorage, gibValue, oldestRecord } from "./ConversationHistoryStorage";
import { DateTimeProvider } from "./ui/DateTime";

vi.mock("./api", () => ({ api: { conversationHistory: vi.fn(), saveConversationHistory: vi.fn() } }));
const GiB = 1024 ** 3;
const settings: ConversationHistorySettings = {
  policy: { revision: 0, conversation_history_limit_bytes: GiB, min_bytes: 64 * 1024 ** 2, max_bytes: 1024 * GiB },
  usage: {
    state: "complete",
    used_bytes: GiB / 2,
    over_limit: false,
    observed_at: "2026-11-13T10:00:00Z",
    estimating: false,
    collections: [{ name: "conversation_events", used_bytes: GiB / 4, records: 10, oldest_record_at: "2026-11-01T10:00:00Z" }],
    categories: [{ name: "tools", used_bytes: GiB / 8 }],
  },
};
beforeEach(() => {
  vi.resetAllMocks();
  vi.stubGlobal("matchMedia", vi.fn().mockReturnValue({ matches: false, addEventListener: vi.fn(), removeEventListener: vi.fn() }));
  vi.mocked(api.conversationHistory).mockResolvedValue(settings);
});
afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

function render(component: ReactElement) {
  return renderComponent(<MantineProvider env="test">{component}</MantineProvider>);
}

it("describes the time of the complete estimate and clears it after a read error", async () => {
  render(<DateTimeProvider timeZone="Pacific/Honolulu"><ConversationHistoryStorage /></DateTimeProvider>);
  const input = screen.getByRole("spinbutton", { name: "Conversation history limit" });
  const measurement = "Last measured: 2026-11-13 00:00:00 Pacific/Honolulu (UTC-10:00)";
  await waitFor(() => expect(input).toHaveAccessibleDescription(`Used 512 MiB of 1 GiB (50%) The oldest records are removed when the limit is reached. ${measurement}`));
  fireEvent.focus(input);
  expect(await screen.findByRole("tooltip")).toHaveTextContent(measurement);

  vi.mocked(api.conversationHistory).mockRejectedValue(new Error("down"));
  fireEvent.focus(window);
  expect(await screen.findByRole("alert")).toHaveTextContent("Conversation history settings are unavailable.");
  expect(input).toHaveAccessibleDescription("Usage unknown The oldest records are removed when the limit is reached.");
  expect(screen.queryByRole("tooltip")).not.toBeInTheDocument();
});

it("shows the usage and dates in the owner's time zone in read-only mode", async () => {
  render(<DateTimeProvider timeZone="Pacific/Honolulu"><ConversationHistoryStorage readOnly /></DateTimeProvider>);
  expect(await screen.findByText(/Used: 0.500 GiB of 1.000 GiB/)).toBeVisible();
  expect(screen.queryByRole("spinbutton")).not.toBeInTheDocument();
  expect(screen.getByText(/Tools and their output: 0.125 GiB/)).toBeInTheDocument();
  expect(screen.getByText("2026-11-13 00:00:00 Pacific/Honolulu (UTC-10:00)")).toBeVisible();
  expect(screen.getByText(/Events: 0.250 GiB, the oldest record: 2026-11-01 Pacific\/Honolulu \(UTC-10:00\), \d+ days ago/)).toBeInTheDocument();
});

it("warns before lowering, saves with the revision and refuses a limit out of bounds", async () => {
  render(<ConversationHistoryStorage />);
  const input = screen.getByLabelText("Conversation history limit");
  await waitFor(() => expect(input).toHaveValue(1));
  for (const value of ["0", "0.01", "2000"]) {
    fireEvent.change(input, { target: { value } });
    expect(screen.getByRole("button", { name: "Save" })).toBeDisabled();
  }
  fireEvent.change(input, { target: { value: "0.5" } });
  expect(screen.getByText(/Lowering this limit removes the oldest/)).toBeInTheDocument();
  vi.mocked(api.saveConversationHistory).mockResolvedValue({ ...settings, policy: { ...settings.policy, revision: 1, conversation_history_limit_bytes: GiB / 2 } });
  fireEvent.click(screen.getByRole("button", { name: "Save" }));
  await waitFor(() => expect(api.saveConversationHistory).toHaveBeenCalledWith(0, GiB / 2));
  await waitFor(() => expect(input).toHaveValue(0.5));
});

it("does not invent a use it has not estimated", async () => {
  vi.mocked(api.conversationHistory).mockResolvedValue({ ...settings, usage: { ...settings.usage, state: "estimating", used_bytes: undefined, estimating: true } });
  render(<ConversationHistoryStorage readOnly />);
  expect(await screen.findByText(/Used: Estimating…/)).toBeInTheDocument();
  expect(screen.queryByLabelText("Conversation history breakdown")).not.toBeInTheDocument();
});

it("counts the days of the oldest record", () => {
  expect(oldestRecord("2026-11-10T00:00:00Z", "America/New_York", Date.parse("2026-11-13T12:00:00Z")))
    .toBe("the oldest record: 2026-11-09 America/New_York (UTC-05:00), 3 days ago");
  expect(oldestRecord("2026-11-12T12:00:00Z", "UTC", Date.parse("2026-11-13T12:00:00Z")))
    .toBe("the oldest record: 2026-11-12 UTC, 1 day ago");
});

it("saves a fraction of a GiB as whole bytes", async () => {
  render(<ConversationHistoryStorage />);
  const input = screen.getByLabelText("Conversation history limit");
  await waitFor(() => expect(input).toHaveValue(1));
  fireEvent.change(input, { target: { value: "1.1" } });
  const bytes = Math.round(1.1 * GiB);
  vi.mocked(api.saveConversationHistory).mockResolvedValue({ ...settings, policy: { ...settings.policy, revision: 1, conversation_history_limit_bytes: bytes } });
  fireEvent.click(screen.getByRole("button", { name: "Save" }));
  await waitFor(() => expect(api.saveConversationHistory).toHaveBeenCalledWith(0, bytes));
  expect(Number.isSafeInteger(vi.mocked(api.saveConversationHistory).mock.calls[0][1])).toBe(true);
  await waitFor(() => expect(input).toHaveValue(1.1));
  expect(gibValue(Math.round(0.3 * GiB))).toBe("0.3");
  // Every stored limit reads back to its own bytes, the minimum and odd ones too.
  for (const stored of [64 * 1024 ** 2, 100287488, 67645735, 1024 * GiB - 1]) {
    expect(Math.round(Number(gibValue(stored)) * GiB)).toBe(stored);
  }
  expect(gibValue(64 * 1024 ** 2)).toBe("0.0625");
});

it("keeps a failed save's alert through a later read", async () => {
  render(<ConversationHistoryStorage />);
  const input = screen.getByLabelText("Conversation history limit");
  await waitFor(() => expect(input).toHaveValue(1));
  fireEvent.change(input, { target: { value: "2" } });
  vi.mocked(api.saveConversationHistory).mockRejectedValue(new Error("save refused"));
  fireEvent.click(screen.getByRole("button", { name: "Save" }));
  expect(await screen.findByRole("alert")).toHaveTextContent("save refused");
  fireEvent.focus(window);
  await waitFor(() => expect(api.conversationHistory).toHaveBeenCalledTimes(2));
  await new Promise((resolve) => setTimeout(resolve, 0));
  expect(screen.getByRole("alert")).toHaveTextContent("save refused");
  expect(input).toHaveValue(2);
});

it("shows a failed pass beside an earlier estimate", async () => {
  vi.mocked(api.conversationHistory).mockResolvedValue({ ...settings, usage: { ...settings.usage, error: "removal_failed" } });
  render(<ConversationHistoryStorage readOnly />);
  expect(await screen.findByText(/The last history pass failed \(removal_failed\)/)).toBeInTheDocument();
  expect(screen.getByText(/Used: 0.500 GiB of 1.000 GiB/)).toBeInTheDocument();
});

it("warns about failed retention and retries the saved limit with its revision", async () => {
  const policy = { ...settings.policy, revision: 5 };
  const failed = { ...settings, policy, usage: { ...settings.usage, error: "removal_failed" } };
  vi.mocked(api.conversationHistory).mockResolvedValue(failed);
  vi.mocked(api.saveConversationHistory).mockResolvedValue({
    ...settings,
    policy: { ...policy, revision: 6 },
  });
  render(<ConversationHistoryStorage />);

  expect(await screen.findByText(/The last history pass failed/)).toBeVisible();
  const save = screen.getByRole("button", { name: "Save" });
  expect(save).toBeEnabled();
  fireEvent.click(save);
  await waitFor(() => expect(api.saveConversationHistory).toHaveBeenCalledWith(5, GiB));
  await waitFor(() => expect(screen.queryByText(/The last history pass failed/)).not.toBeInTheDocument());
  expect(screen.getByRole("status")).toHaveTextContent("Saved");
});

it("clears a failed read once a later read succeeds", async () => {
  vi.mocked(api.conversationHistory).mockRejectedValueOnce(new Error("down"));
  render(<ConversationHistoryStorage />);
  expect(await screen.findByRole("alert")).toHaveTextContent("Conversation history settings are unavailable.");
  fireEvent.focus(window);
  await waitFor(() => expect(screen.queryByRole("alert")).not.toBeInTheDocument());
  expect(screen.getByLabelText("Conversation history limit")).toHaveValue(1);
});

it("clears a failed read once a save answers with the settings", async () => {
  vi.mocked(api.conversationHistory).mockResolvedValueOnce(settings).mockRejectedValueOnce(new Error("down"));
  render(<ConversationHistoryStorage />);
  const input = screen.getByLabelText("Conversation history limit");
  await waitFor(() => expect(input).toHaveValue(1));
  fireEvent.focus(window);
  expect(await screen.findByRole("alert")).toHaveTextContent("Conversation history settings are unavailable.");
  fireEvent.change(input, { target: { value: "2" } });
  vi.mocked(api.saveConversationHistory).mockResolvedValue({ ...settings, policy: { ...settings.policy, revision: 1, conversation_history_limit_bytes: 2 * GiB } });
  fireEvent.click(screen.getByRole("button", { name: "Save" }));
  await waitFor(() => expect(screen.queryByRole("alert")).not.toBeInTheDocument());
  expect(input).toHaveValue(2);
});
