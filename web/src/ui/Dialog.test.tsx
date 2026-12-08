// @vitest-environment jsdom
import "@testing-library/jest-dom/vitest";
import { MantineProvider } from "@mantine/core";
import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { Dialog } from "./Dialog";

beforeEach(() => {
  vi.stubGlobal("matchMedia", vi.fn().mockReturnValue({
    matches: false, addEventListener: vi.fn(), removeEventListener: vi.fn(),
  }));
});
afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

it("ignores a lower dialog's cancel until the top dialog closes", async () => {
  const cancelLower = vi.fn();
  const cancelUpper = vi.fn();
  const dialogs = (upperOpened: boolean) => <MantineProvider>
    <Dialog opened title="Lower dialog" onCancel={cancelLower} classNames={{ overlay: "lower-scrim" }} />
    <Dialog opened={upperOpened} title="Upper dialog" onCancel={cancelUpper} classNames={{ overlay: "upper-scrim" }} />
  </MantineProvider>;
  const view = render(dialogs(true));
  await screen.findByRole("dialog", { name: "Upper dialog" });
  const lowerScrim = document.querySelector(".lower-scrim")!;
  fireEvent.click(lowerScrim);
  expect(cancelLower).not.toHaveBeenCalled();
  fireEvent.click(document.querySelector(".upper-scrim")!);
  expect(cancelUpper).toHaveBeenCalledTimes(1);

  view.rerender(dialogs(false));
  fireEvent.click(lowerScrim);
  expect(cancelLower).toHaveBeenCalledTimes(1);
});

it("ignores backdrop clicks while busy and protects acknowledgement-only dialogs", async () => {
  const cancel = vi.fn();
  const dialog = (busy: boolean, onCancel?: () => void) => <MantineProvider>
    <Dialog opened title="Shared dialog" busy={busy} onCancel={onCancel} cancelOnEscape
      classNames={{ overlay: "test-scrim" }}>Dialog content</Dialog>
  </MantineProvider>;
  const view = render(dialog(false, cancel));
  const content = await screen.findByRole("dialog", { name: "Shared dialog" });
  const scrim = document.querySelector(".test-scrim")!;
  view.rerender(dialog(true, cancel));
  expect(content).toHaveFocus();
  fireEvent.click(scrim);
  expect(cancel).not.toHaveBeenCalled();
  view.rerender(dialog(false));
  expect(screen.queryByRole("button")).toBeNull();
  fireEvent.click(scrim);
  fireEvent.keyDown(content, { key: "Escape" });
  expect(content).toBeInTheDocument();
  expect(cancel).not.toHaveBeenCalled();
});
