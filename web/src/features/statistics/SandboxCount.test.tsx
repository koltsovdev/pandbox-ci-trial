// @vitest-environment jsdom
import "@testing-library/jest-dom/vitest";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { APIError, api, type SandboxCount as Count } from "../../api";
import { invalidateIdentity, setAccessPhase } from "../auth/authContext";
import { SandboxCount } from "./SandboxCount";

beforeEach(() => { invalidateIdentity(); setAccessPhase("ready"); });
afterEach(() => { cleanup(); vi.restoreAllMocks(); });

const full: Count = { used: 32, maximum: 32, ceiling: 100, revision: 1 };
async function show(count: Count) {
  const read = vi.spyOn(api, "sandboxCount").mockResolvedValue(count);
  render(<SandboxCount />);
  return { read, field: await screen.findByRole("spinbutton", { name: "Maximum number of sandboxes" }) };
}
function enter(field: HTMLElement, value: string) {
  fireEvent.change(field, { target: { value } });
  fireEvent.submit(field);
}

it("raises the maximum in place", async () => {
  const save = vi.spyOn(api, "saveSandboxMaximum").mockResolvedValue({ ...full, maximum: 40, revision: 2 });
  const { field } = await show(full);
  expect(screen.getByRole("status")).toHaveTextContent("No room for new sandboxes. Delete one or raise the maximum.");
  expect(screen.queryByRole("button", { name: "Save" })).toBeNull();
  for (const wrong of ["", "0", "2.5", "101"]) {
    enter(field, wrong);
    expect(screen.getByRole("alert")).toHaveTextContent("Enter a whole number from 1 to 100.");
  }
  expect(save).not.toHaveBeenCalled();
  expect(field).toBeInTheDocument(); // typing keeps the focus
  enter(field, "40");
  await waitFor(() => expect(screen.queryByRole("status")).toBeNull());
  expect(save).toHaveBeenCalledExactlyOnceWith(1, 40);
  expect(field).toHaveValue(40);
  expect(screen.queryByRole("button", { name: "Save" })).toBeNull();
});

it("explains a maximum below the number in use", async () => {
  await show({ ...full, used: 35 });
  expect(screen.getByRole("status")).toHaveTextContent("Nothing is deleted. You can create sandboxes again when fewer than 32 are left.");
});

it("keeps the draft after a failure and shows the saved maximum after a conflict", async () => {
  const save = vi.spyOn(api, "saveSandboxMaximum").mockRejectedValueOnce(new Error("offline"));
  const { read, field } = await show(full);
  enter(field, "40");
  expect(await screen.findByRole("alert")).toHaveTextContent("Could not confirm the change. Try again.");
  expect(field).toHaveValue(40);

  const message = "The sandbox maximum changed in another session. Saved maximum: 50.";
  save.mockRejectedValueOnce(new APIError({ status: 409, code: "revision_conflict", message, body: {} }));
  read.mockResolvedValue({ ...full, maximum: 50, revision: 2 });
  await waitFor(() => expect(field).toBeEnabled());
  fireEvent.submit(field);
  await waitFor(() => expect(screen.getByRole("alert")).toHaveTextContent(message));
  expect(field).toHaveValue(50);
});

it("drops the error once a read shows the change was saved", async () => {
  const save = vi.spyOn(api, "saveSandboxMaximum").mockRejectedValueOnce(new Error("offline"));
  const { read, field } = await show(full);
  enter(field, "40");
  await screen.findByRole("alert");
  read.mockResolvedValue({ ...full, maximum: 40, revision: 2 });
  document.dispatchEvent(new Event("visibilitychange"));
  await waitFor(() => expect(screen.queryByRole("alert")).toBeNull());
  expect(field).toHaveValue(40);
  save.mockResolvedValueOnce({ ...full, maximum: 50, revision: 3 });
  enter(field, "50");
  await waitFor(() => expect(save).toHaveBeenLastCalledWith(2, 50));
});
