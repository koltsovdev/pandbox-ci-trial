import { expect } from "vitest";
import { fireEvent, screen, waitFor } from "@testing-library/react";

// The lists need both; jsdom has neither.
globalThis.ResizeObserver ??= class { observe() {} unobserve() {} disconnect() {} };
HTMLElement.prototype.scrollIntoView ??= () => {};

/** The closed row of a list. A label lookup is much faster in jsdom than a role over the whole form. */
export const setting = (name: string) => screen.getByLabelText<HTMLButtonElement>(name, { selector: ".ui-select-trigger" });
export const createButton = () => screen.getByText("Create sandbox", { selector: "button" });
// Without a layout the open list counts as scrolled out of view, so roles would need `hidden`.
export const options = () => [...document.querySelectorAll<HTMLElement>('.ui-select [role="option"]')];

/** Picks an option of one of the wizard's lists. */
export function pick(list: string, option: string) {
  fireEvent.click(setting(list));
  const found = options().filter(item => item.textContent!.startsWith(option));
  expect(found, `${option} in ${list}`).toHaveLength(1);
  fireEvent.click(found[0]);
}
export const openAs = (option: "Chat" | "Agent in terminal" | "Shell only") => pick("Open as", option);

/** A button of the open environment list: Edit profile … or + Create profile. */
export const environmentButton = (name: string) => name.startsWith("Edit")
  ? screen.getByLabelText(name, { selector: "button" }) : screen.getByText(name, { selector: "button" });
export function environmentAction(name: string) {
  fireEvent.click(setting("Environment"));
  fireEvent.click(environmentButton(name));
}
export async function loadedEnvironmentAction(name: string) {
  await waitFor(() => expect(setting("Environment").textContent).not.toContain("Choose an environment"));
  environmentAction(name);
}
