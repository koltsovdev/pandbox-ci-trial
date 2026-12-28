// @vitest-environment jsdom
import "@testing-library/jest-dom/vitest";
import { MantineProvider } from "@mantine/core";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { api, type SandboxNames as Names } from "../../api";
import { invalidateIdentity, setAccessPhase } from "../auth/authContext";
import { SandboxNames } from "./SandboxNames";

beforeEach(() => {
  invalidateIdentity();
  setAccessPhase("ready");
  vi.stubGlobal("matchMedia", vi.fn().mockReturnValue({ matches: false, addEventListener: vi.fn(), removeEventListener: vi.fn() }));
  Element.prototype.scrollIntoView = vi.fn();
  vi.stubGlobal("ResizeObserver", class { observe() {} unobserve() {} disconnect() {} });
});
afterEach(() => { cleanup(); vi.restoreAllMocks(); vi.unstubAllGlobals(); });

it("saves the chosen set at once and keeps the saved one after a failure", async () => {
  const names: Names = { set: "space", revision: 0, sets: [
    { key: "space", label: "Space", examples: ["mars", "jupiter", "saturn"] },
    { key: "fruits", label: "Fruits", examples: ["apple", "banana", "orange"] },
  ] };
  vi.spyOn(api, "sandboxNames").mockResolvedValue(names);
  const save = vi.spyOn(api, "saveSandboxNames").mockRejectedValueOnce(new Error("The settings are unavailable."));
  // Without layout Mantine takes the button for scrolled away and hides its list.
  render(<MantineProvider env="test"><SandboxNames /></MantineProvider>);
  const list = screen.getByRole("combobox", { name: "Names for new sandboxes" });
  const choose = async () => {
    await waitFor(() => expect(list).toBeEnabled());
    fireEvent.click(list);
    fireEvent.click(await screen.findByRole("option", { name: /Fruits/ }));
  };
  await choose();
  expect(await screen.findByRole("alert")).toHaveTextContent("The settings are unavailable.");
  expect(list).toHaveTextContent("Space");
  save.mockResolvedValueOnce({ ...names, set: "fruits", revision: 1 });
  await choose();
  await waitFor(() => expect(list).toHaveTextContent("Fruits"));
  expect(save.mock.calls).toEqual([[0, "fruits"], [0, "fruits"]]);
  expect(screen.queryByRole("alert")).toBeNull();
});
