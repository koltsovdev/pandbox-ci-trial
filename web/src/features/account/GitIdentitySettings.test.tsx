// @vitest-environment jsdom
import "@testing-library/jest-dom/vitest";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { APIError, api, type GitIdentitySettings as Settings } from "../../api";
import { GitIdentitySettings } from "./GitIdentitySettings";

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});

const fallback = { name: "Pandbox Agent", email: "agent@pandbox.invalid" };
const settings = (name: string, email: string, revision: number): Settings => ({ name, email, revision, default: fallback });

it("shows the default until a saved identity, saves both fields and clears back to the default", async () => {
  vi.spyOn(api, "gitIdentitySettings").mockResolvedValue(settings("", "", 0));
  const save = vi.spyOn(api, "saveGitIdentitySettings")
    .mockResolvedValueOnce(settings("Claude Code via Pandbox", "bot@example.com", 1))
    .mockResolvedValueOnce(settings("", "", 2));
  render(<GitIdentitySettings />);
  expect(await screen.findByText("New sandboxes commit as Pandbox Agent <agent@pandbox.invalid>, the default.")).toBeInTheDocument();
  const name = screen.getByLabelText("Name");
  const email = screen.getByLabelText("Email");
  expect(name).toHaveValue("");
  expect(name).toHaveAttribute("placeholder", "Pandbox Agent");
  expect(email).toHaveAttribute("placeholder", "agent@pandbox.invalid");
  const submit = screen.getByRole("button", { name: "Save" });
  expect(submit).toBeDisabled();

  fireEvent.change(name, { target: { value: " Claude Code via Pandbox " } });
  fireEvent.change(email, { target: { value: "bot@example.com" } });
  fireEvent.click(submit);
  expect(await screen.findByText("New sandboxes commit as Claude Code via Pandbox <bot@example.com>.")).toBeInTheDocument();
  expect(save).toHaveBeenLastCalledWith(0, " Claude Code via Pandbox ", "bot@example.com");
  expect(name).toHaveValue("Claude Code via Pandbox");
  expect(screen.getByRole("status")).toHaveTextContent("Saved");
  expect(submit).toBeDisabled();

  fireEvent.change(name, { target: { value: "" } });
  fireEvent.change(email, { target: { value: "" } });
  fireEvent.click(submit);
  expect(await screen.findByText("New sandboxes commit as Pandbox Agent <agent@pandbox.invalid>, the default.")).toBeInTheDocument();
  expect(save).toHaveBeenLastCalledWith(1, "", "");
});

it("shows the server's reason for an invalid identity and reloads the saved one after a conflict", async () => {
  const load = vi.spyOn(api, "gitIdentitySettings")
    .mockResolvedValueOnce(settings("", "", 0))
    .mockResolvedValueOnce(settings("Other", "other@example.com", 4));
  vi.spyOn(api, "saveGitIdentitySettings")
    .mockRejectedValueOnce(new APIError({ status: 400, code: "invalid_git_identity", message: "Enter both a name and an email, or clear both to use the default.", body: {} }))
    .mockRejectedValueOnce(new APIError({ status: 409, code: "revision_conflict", message: "Git identity changed in another session. Saved Git identity: Other <other@example.com>.", body: {} }));
  render(<GitIdentitySettings />);
  await waitFor(() => expect(screen.getByLabelText("Name")).toBeEnabled());
  fireEvent.change(screen.getByLabelText("Name"), { target: { value: "Ana" } });
  fireEvent.click(screen.getByRole("button", { name: "Save" }));
  expect(await screen.findByRole("alert")).toHaveTextContent("Enter both a name and an email");

  fireEvent.change(screen.getByLabelText("Email"), { target: { value: "ana@example.com" } });
  fireEvent.click(screen.getByRole("button", { name: "Save" }));
  expect(await screen.findByRole("alert")).toHaveTextContent("Saved Git identity: Other <other@example.com>.");
  expect(await screen.findByText("New sandboxes commit as Other <other@example.com>.")).toBeInTheDocument();
  expect(screen.getByLabelText("Name")).toHaveValue("Other");
  expect(load).toHaveBeenCalledTimes(2);
});

it("says the setting is unavailable when it cannot be read", async () => {
  vi.spyOn(api, "gitIdentitySettings").mockRejectedValue(new Error("Git identity settings are unavailable"));
  render(<GitIdentitySettings />);
  expect(await screen.findByText("The saved Git identity is unavailable.")).toBeInTheDocument();
  expect(screen.getByLabelText("Name")).toBeDisabled();
  expect(screen.getByRole("alert")).toHaveTextContent("Git identity settings are unavailable");
});
