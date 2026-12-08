// @vitest-environment jsdom
import "@testing-library/jest-dom/vitest";
import "./App.test.fixtures";
import { authenticatedFetch, jsonResponse } from "./App.test.fixtures";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { App } from "./App";

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});

// Codex login replaces Settings in the main view, which unmounts the profile
// editor; it must ask before discarding the draft, like any other navigation.
it("asks before Codex login from the New sandbox dialog discards an unsaved profile draft", async () => {
  const loginStarts: string[] = [];
  vi.stubGlobal("fetch", authenticatedFetch(async (path, init) => {
    if (path === "/api/v1/api-connections") return jsonResponse({ api_connections: [] });
    if (path === "/api/v1/integrations/codex/login" && init?.method === "POST") {
      loginStarts.push(path);
      return jsonResponse(undefined, 503);
    }
  }));
  const confirm = vi.spyOn(window, "confirm").mockReturnValue(false);
  render(<App />);
  fireEvent.click(await screen.findByRole("button", { name: /Settings/ }));
  fireEvent.click(screen.getByRole("tab", { name: "Profiles" }));
  fireEvent.click(await screen.findByRole("button", { name: "Create profile" }));
  const profileDialog = await screen.findByRole("dialog", { name: "Create profile" });
  const profileName = within(profileDialog).getByRole("textbox", { name: "Profile name" });
  fireEvent.change(profileName, { target: { value: "Unsaved draft" } });

  fireEvent.click(screen.getByRole("button", { name: /New session/ }));
  const dialog = await screen.findByRole("dialog", { name: "New sandbox" });
  fireEvent.click(within(dialog).getByRole("button", { name: "Connect Codex", hidden: true }));

  expect(confirm).toHaveBeenCalledWith("Discard your profile changes?");
  expect(loginStarts).toEqual([]);
  expect(document.querySelector(".codex-login-view")).toBeNull();
  expect(screen.getByRole("dialog", { name: "New sandbox" })).toBeInTheDocument();
  fireEvent.click(within(dialog).getByRole("button", { name: "Close new sandbox" }));
  await waitFor(() => expect(screen.queryByRole("dialog", { name: "New sandbox" })).not.toBeInTheDocument());
  expect(profileName).toHaveValue("Unsaved draft");
});
