// @vitest-environment jsdom
import "@testing-library/jest-dom/vitest";
import { MantineProvider } from "@mantine/core";
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { api, APIError, type ThemeSettings } from "../../api";
import { accountColorSchemeManager, OwnerThemeProvider, useOwnerTheme } from "./OwnerThemeProvider";

beforeEach(() => {
  vi.stubGlobal("matchMedia", vi.fn().mockReturnValue({ matches: false, addEventListener: vi.fn(), removeEventListener: vi.fn() }));
  window.localStorage.clear();
});

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

function Controls() {
  const { available, busy, error, theme, save } = useOwnerTheme();
  return <>
    <p role="status">{theme} {error}</p>
    <button disabled={!available || busy} onClick={() => save("light")}>Save light</button>
  </>;
}

function account(owner: string) {
  return <MantineProvider defaultColorScheme="dark" colorSchemeManager={accountColorSchemeManager}>
    <OwnerThemeProvider key={owner}><Controls /></OwnerThemeProvider>
  </MantineProvider>;
}

const saveButton = () => screen.getByRole("button", { name: "Save light" });
const scheme = () => document.documentElement.getAttribute("data-mantine-color-scheme");

it("reads the saved revision after a 409 before applying the persisted theme", async () => {
  let finishReload!: (settings: ThemeSettings) => void;
  const read = vi.spyOn(api, "themeSettings")
    .mockResolvedValueOnce({ theme: "dark", revision: 1 })
    .mockImplementationOnce(() => new Promise(resolve => { finishReload = resolve; }));
  const save = vi.spyOn(api, "saveThemeSettings").mockRejectedValueOnce(new APIError({
    status: 409, code: "revision_conflict", body: {}, message: "Theme changed",
  }));
  render(account("first"));
  await waitFor(() => expect(saveButton()).toBeEnabled());
  fireEvent.click(saveButton());
  await waitFor(() => expect(read).toHaveBeenCalledTimes(2));
  expect(save).toHaveBeenCalledWith(1, { theme: "light" }, expect.any(AbortSignal));
  expect(read.mock.calls[1][0]).toBe(save.mock.calls[0][2]);
  expect(saveButton()).toBeDisabled();
  expect(scheme()).toBe("dark");
  expect(accountColorSchemeManager.get("light")).toBe("dark");
  await act(async () => finishReload({ theme: "light", revision: 2 }));
  expect(scheme()).toBe("light");
  expect(accountColorSchemeManager.get("dark")).toBe("light");
  expect(screen.getByRole("status")).toHaveTextContent("The saved settings have been reloaded.");
  expect(saveButton()).toBeEnabled();
});

it("aborts a pending write when the owner changes and ignores its late result", async () => {
  let finishSave!: (settings: ThemeSettings) => void;
  vi.spyOn(api, "themeSettings").mockResolvedValue({ theme: "dark", revision: 1 });
  const save = vi.spyOn(api, "saveThemeSettings")
    .mockImplementationOnce(() => new Promise(resolve => { finishSave = resolve; }));
  const view = render(account("first"));
  await waitFor(() => expect(saveButton()).toBeEnabled());
  fireEvent.click(saveButton());
  const signal = save.mock.calls[0][2];
  expect(signal?.aborted).toBe(false);
  expect(saveButton()).toBeDisabled();
  view.rerender(account("second"));
  expect(signal?.aborted).toBe(true);
  await waitFor(() => expect(saveButton()).toBeEnabled());
  await act(async () => finishSave({ theme: "light", revision: 2 }));
  expect(scheme()).toBe("dark");
  expect(accountColorSchemeManager.get("light")).toBe("dark");
  expect(screen.getByRole("status")).toHaveTextContent(/^dark$/);
});
