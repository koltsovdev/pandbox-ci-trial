// @vitest-environment jsdom
import "@testing-library/jest-dom/vitest";
import { MantineProvider } from "@mantine/core";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { api, type MattermostSettings as Settings } from "../../api";
import { APIError } from "../../httpError";
import { confirmAccessReady, setAccessPhase } from "../auth/authContext";
import { AuthInterruption } from "../auth/authOutcome";
import { MattermostSettings } from "./MattermostSettings";

vi.mock("../../api", () => ({
  api: {
    mattermostSettings: vi.fn(),
    saveMattermostSettings: vi.fn(),
    disconnectMattermost: vi.fn(),
    issueMattermostBindingCode: vi.fn(),
  },
}));

beforeEach(() => {
  vi.stubGlobal("matchMedia", vi.fn().mockReturnValue({ matches: false, addEventListener: vi.fn(), removeEventListener: vi.fn() }));
});

afterEach(() => {
  cleanup();
  vi.resetAllMocks();
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

async function openSettings(action: "Connect" | "Manage") {
  await act(async () => { render(<MattermostSettings />, { wrapper: MantineProvider }); });
  await act(async () => { fireEvent.click(screen.getByRole("button", { name: `${action} Mattermost` })); });
}

it("shows the new command in the linked Mattermost settings", async () => {
  vi.mocked(api.mattermostSettings).mockResolvedValue({
    server_url: "https://chat.example.test",
    public_url: "https://pandbox.example.test",
    detected_public_url: "",
    bot_id: "verified-bot",
    bot_username: "pandbox",
    bound_user_id: "owner",
    agent_identity_override: "not_checked_yet",
    channel_header_mode: "off",
  });
  await openSettings("Manage");
  const binding = screen.getByRole("region", { name: "Owner binding" });
  const command = within(binding).getByText("new", { selector: "code" });
  expect(command).toBeVisible();
  expect(command.parentElement).toHaveTextContent("Add the bot to a channel and send new to start a session.");
});

it("clears a code the server has retired and offers a fresh code", async () => {
  vi.useFakeTimers();
  const settings: Settings = {
    server_url: "https://chat.example.test",
    public_url: "https://v1.example.test",
    detected_public_url: "",
    bot_id: "verified-bot",
    bot_username: "pandbox",
    bound_user_id: "",
    agent_identity_override: "not_checked_yet",
    channel_header_mode: "off",
  };
  const code = { code: "retired-code-fixture", expires_at: "2026-11-20T12:00:00Z" };
  vi.mocked(api.mattermostSettings).mockResolvedValue(settings);
  vi.mocked(api.issueMattermostBindingCode).mockResolvedValue(code);

  await openSettings("Manage");
  await act(async () => {
    fireEvent.click(screen.getByRole("button", { name: "Generate code" }));
  });
  expect(screen.getByText(code.code)).toBeVisible();
  await act(async () => { await vi.advanceTimersByTimeAsync(2000); });
  expect(screen.queryByText(code.code)).not.toBeInTheDocument();
  expect(screen.getByText(/This code is no longer valid/)).toBeVisible();
  expect(screen.getByRole("button", { name: "Generate a new code" })).toBeEnabled();
});

it("keeps edits to the saved callback after MFA recovery and does not resubmit the token", async () => {
  const saved: Settings = {
    server_url: "https://old-chat.example.test",
    public_url: "https://old-v1.example.test",
    detected_public_url: "",
    bot_id: "old-bot",
    bot_username: "pandbox",
    bound_user_id: "owner",
    agent_identity_override: "not_checked_yet",
    channel_header_mode: "full",
  };
  const update = { server_url: saved.server_url, public_url: "https://new-v1.example.test", bot_token: undefined };
  vi.mocked(api.mattermostSettings).mockResolvedValue(saved);
  vi.mocked(api.saveMattermostSettings)
    .mockImplementationOnce(async () => {
      setAccessPhase("recheck_required");
      throw new AuthInterruption("required");
    })
    .mockResolvedValueOnce({
      ...saved,
      public_url: update.public_url,
    });

  await openSettings("Manage");
  expect(screen.queryByLabelText("Mattermost server URL")).not.toBeInTheDocument();
  expect(screen.getByText(saved.server_url, { exact: true })).toBeVisible();
  expect(screen.queryByLabelText("Bot token")).not.toBeInTheDocument();
  fireEvent.change(screen.getByLabelText("Public Pandbox URL"), { target: { value: update.public_url } });
  await act(async () => { fireEvent.click(screen.getByRole("button", { name: "Save settings" })); });
  expect(api.saveMattermostSettings).toHaveBeenCalledWith(update);
  expect(screen.queryByRole("dialog", { name: "Mattermost" })).not.toBeInTheDocument();

  const reads = vi.mocked(api.mattermostSettings).mock.calls.length;
  await act(async () => { confirmAccessReady(); });
  expect(api.mattermostSettings).toHaveBeenCalledTimes(reads + 1);
  await act(async () => { fireEvent.click(screen.getByRole("button", { name: "Save settings" })); });
  expect(api.saveMattermostSettings).toHaveBeenCalledTimes(2);
  expect(api.saveMattermostSettings).toHaveBeenLastCalledWith(update);
  expect(screen.queryByLabelText("Bot token")).not.toBeInTheDocument();
});

it("uses the detected address, clears the bot token and gives the owner a direct-message code", async () => {
  const initial: Settings = {
    server_url: "",
    public_url: "",
    detected_public_url: "https://v1.example.test",
    bot_id: "",
    bot_username: "",
    bound_user_id: "",
    agent_identity_override: "not_checked_yet",
    channel_header_mode: "off",
  };
  vi.mocked(api.mattermostSettings).mockResolvedValue(initial);
  vi.mocked(api.saveMattermostSettings).mockResolvedValue({
    ...initial,
    server_url: "https://chat.example.test",
    public_url: initial.detected_public_url,
    bot_id: "verified-bot",
    bot_username: "pandbox",
  });
  vi.mocked(api.issueMattermostBindingCode).mockResolvedValue({
    code: "012345",
    expires_at: new Date(Date.now() + 300000).toISOString(),
  });

  await openSettings("Connect");
  const server = await screen.findByLabelText("Mattermost server URL");
  const token = screen.getByLabelText("Bot token");
  const address = screen.getByLabelText("Public Pandbox URL");
  expect(address).toHaveAttribute("placeholder", initial.detected_public_url);
  expect(address).toHaveAccessibleDescription("Used for button callbacks.");
  fireEvent.change(server, { target: { value: "https://chat.example.test" } });
  fireEvent.change(token, { target: { value: "secret-token-fixture" } });
  fireEvent.click(screen.getByRole("button", { name: "Verify and save" }));
  await waitFor(() => expect(api.saveMattermostSettings).toHaveBeenCalledWith({
    server_url: "https://chat.example.test",
    public_url: "",
    bot_token: "secret-token-fixture",
  }));
  expect(await screen.findByText("@pandbox")).toBeVisible();
  expect(screen.queryByLabelText("Bot token")).not.toBeInTheDocument();
  fireEvent.click(screen.getByRole("button", { name: "Generate code" }));
  expect(await screen.findByText("012 345")).toBeVisible();
  expect(screen.getByRole("region", { name: "Owner binding" })).toHaveTextContent("Send this code to @pandbox in a private message.");
  expect(screen.getByRole("button", { name: "Copy code" })).toBeEnabled();
});

it("ignores delayed configuration and binding reads after a confirmed Disconnect", async () => {
  vi.useFakeTimers();
  const saved: Settings = {
    server_url: "https://chat.example.test", public_url: "https://pandbox.example.test", detected_public_url: "",
    bot_id: "verified-bot", bot_username: "pandbox", bound_user_id: "",
    agent_identity_override: "supported",
    channel_header_mode: "off",
  };
  const code = { code: "disconnect-code", expires_at: "2026-11-20T12:00:00Z" };
  vi.mocked(api.mattermostSettings).mockResolvedValue(saved);
  vi.mocked(api.issueMattermostBindingCode).mockResolvedValue(code);
  vi.mocked(api.disconnectMattermost).mockResolvedValue(undefined);
  await openSettings("Manage");
  await act(async () => { fireEvent.click(screen.getByRole("button", { name: "Generate code" })); });
  expect(screen.getByText(code.code)).toBeVisible();
  await act(async () => { fireEvent.click(screen.getByRole("button", { name: "Close" })); });

  let finishRead!: (settings: Settings) => void;
  let finishPoll!: (settings: Settings) => void;
  const read = new Promise<Settings>(resolve => { finishRead = resolve; });
  const poll = new Promise<Settings>(resolve => { finishPoll = resolve; });
  vi.mocked(api.mattermostSettings).mockReturnValueOnce(read).mockReturnValueOnce(poll);
  const reads = vi.mocked(api.mattermostSettings).mock.calls.length;
  await act(async () => { fireEvent.click(screen.getByRole("button", { name: "Manage Mattermost" })); });
  await act(async () => { await vi.advanceTimersByTimeAsync(2000); });
  expect(api.mattermostSettings).toHaveBeenCalledTimes(reads + 2);

  fireEvent.click(screen.getByRole("button", { name: "Disconnect" }));
  await act(async () => { fireEvent.click(screen.getByRole("button", { name: "Disconnect" })); });
  expect(api.disconnectMattermost).toHaveBeenCalledOnce();
  await act(async () => {
    finishRead(saved);
    finishPoll({ ...saved, bound_user_id: "stale-owner" });
  });
  expect(screen.getByRole("button", { name: "Connect Mattermost" })).toBeVisible();
  expect(screen.getByText("Not connected")).toBeVisible();
  expect(screen.queryByRole("dialog")).not.toBeInTheDocument();
});

it("disconnects an unreadable saved configuration using the same confirmation", async () => {
  const empty: Settings = {
    server_url: "", public_url: "", detected_public_url: "https://pandbox.example.test",
    bot_id: "", bot_username: "", bound_user_id: "", agent_identity_override: "not_checked_yet", channel_header_mode: "off",
  };
  const invalid = new APIError({ status: 400, code: "invalid_saved_mattermost_settings", body: {},
    message: "The saved Mattermost configuration is invalid." });
  vi.mocked(api.mattermostSettings).mockRejectedValue(invalid);
  vi.mocked(api.disconnectMattermost).mockImplementation(async () => {
    vi.mocked(api.mattermostSettings).mockResolvedValue(empty);
  });

  await openSettings("Manage");
  expect(await screen.findByRole("alert")).toHaveTextContent(invalid.message);
  fireEvent.click(screen.getByRole("button", { name: "Disconnect" }));
  const confirmation = screen.getByRole("dialog", { name: "Disconnect Mattermost?" });
  expect(within(confirmation).getByText("Pandbox will remove the saved bot token and owner binding. You must link the owner again after reconnecting. Existing rooms will remain.")).toBeVisible();
  await act(async () => { fireEvent.click(within(confirmation).getByRole("button", { name: "Disconnect" })); });
  expect(api.disconnectMattermost).toHaveBeenCalledOnce();
  expect(screen.queryByRole("dialog")).not.toBeInTheDocument();

  await act(async () => { fireEvent.click(screen.getByRole("button", { name: "Connect Mattermost" })); });
  expect(screen.getByLabelText("Mattermost server URL")).toHaveValue("");
  expect(screen.getByLabelText("Bot token")).toHaveValue("");
  expect(screen.getByRole("button", { name: "Verify and save" })).toBeEnabled();
  expect(screen.queryByRole("button", { name: "Disconnect" })).not.toBeInTheDocument();
});
