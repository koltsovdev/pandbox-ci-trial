// @vitest-environment jsdom
import "@testing-library/jest-dom/vitest";
import { cleanup, fireEvent, screen } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import type { MergeQuestion } from "../../api";
import { card, front, listOf, pendingMerge, ready, refusal, renderQuestions, wait } from "./questions.test.fixtures";

type Merge = Partial<MergeQuestion["merge"]>;
const cardOf = (number: number, change: Merge = {}): MergeQuestion => ({ ...ready, number, question: `Request ${number}`,
  merge: { ...ready.merge, iid: number, project: "team/api", can_delete_branch: true, delete_branch: false, ...change } });
const first = cardOf(20), second = cardOf(21);
const on = cardOf(21, { delete_branch: true });

const box = () => card().getByRole("checkbox", { name: "Delete after merge" });
const noBox = () => expect(card().queryByRole("checkbox")).toBeNull();
// Without the styles the name has the words of a wide card and of a narrow one.
const mergeButton = () => card().getByRole("button", { name: /^Merge/ });
const merge = () => fireEvent.click(mergeButton());
const keys = () => screen.getByText(/choose/, { selector: ".deck-keys" });
/** Turns the box and lets the new words on Merge stand. */
const turn = async () => {
  fireEvent.click(box());
  await wait(600);
};
const undo = () => fireEvent.click(screen.getByRole("button", { name: /^Undo/ }));
const key = (key: string) => fireEvent.keyDown(document.activeElement ?? window, { key });

afterEach(() => {
  cleanup();
  vi.useRealTimers();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

async function open(...cards: MergeQuestion[]) {
  const page = renderQuestions({ open: cards });
  await page.ready();
  return page;
}

it.each([
  [false, "merge", "Merging !20 and keeping the branch"],
  [true, "merge_delete_branch", "Merging !20 and deleting the branch"],
])("starts with the latest choice, %s, and Merge follows the box", async (delete_branch, action, label) => {
  const { decide } = await open(cardOf(20, { delete_branch }));
  expect((box() as HTMLInputElement).checked).toBe(delete_branch);
  merge();
  expect(screen.getByText(label)).toBeVisible();
  await wait();
  expect(decide.mock.calls[0][2]).toMatchObject({ action });
});

it("turns with 3 and with a click, and sends nothing until Merge", async () => {
  const { decide } = await open(first);
  expect(box()).toHaveAttribute("aria-keyshortcuts", "3");
  expect(keys()).toHaveTextContent("1–2 choose3 delete branch");
  await wait(599);
  key("3");
  expect(box()).not.toBeChecked();
  await wait(1);
  key("3");
  expect(box()).toBeChecked();
  key("3");
  expect(box()).not.toBeChecked();
  fireEvent.click(box());
  expect(box()).toBeChecked();
  expect(decide).not.toHaveBeenCalled();
  // The keys of the card go on working from the box.
  box().focus();
  await wait(600);
  key("2");
  await wait();
  expect(decide.mock.calls[0][2]).toMatchObject({ action: "merge_delete_branch" });
});

it("stands after the branch and before the checks, and says what it deletes", async () => {
  await open(first);
  const facts = [...front().querySelectorAll(".merge-facts > *")];
  const label = box().closest("label")!;
  expect(facts[facts.indexOf(label) - 1]).toHaveClass("merge-branches");
  expect(facts[facts.indexOf(label) + 1]).toHaveClass("merge-checks");
  expect(label).toHaveAttribute("title", "Deletes feat/retry after the merge (3)");
  expect(box()).toHaveAttribute("aria-description", "Deletes feat/retry after the merge");
});

it("says on Merge what it will do", async () => {
  await open(first);
  expect(mergeButton()).toHaveAccessibleName("Merge");
  await turn();
  expect(mergeButton()).toHaveTextContent("Merge & delete branch");
  await turn();
  expect(mergeButton()).toHaveAccessibleName("Merge");
});

it.each([
  ["a click", merge],
  ["its key", () => key("2")],
])("takes %s only after its words stood for 600 ms", async (_, press) => {
  const { decide } = await open(first);
  await wait(600);
  key("3");
  await wait(400);
  key("3");
  await wait(100);
  key("3");
  await wait(599);
  press();
  // The early press is not remembered.
  await wait(1);
  expect(decide).not.toHaveBeenCalled();
  expect(front()).toHaveAccessibleName("Request 20");
  press();
  await wait();
  expect(decide).toHaveBeenCalledOnce();
  expect(decide.mock.calls[0][2]).toMatchObject({ action: "merge_delete_branch" });
});

it("waits with Merge when the branch turns out to stay, but only if the words changed", async () => {
  const { serve } = await open(on);
  await serve(listOf([cardOf(21, { can_delete_branch: false })]));
  merge();
  expect(screen.queryByText(/^Merging/)).toBeNull();
  await wait(600);
  merge();
  expect(screen.getByText("Merging !21 and keeping the branch")).toBeVisible();
  cleanup();
  const other = await open(first);
  await other.serve(listOf([cardOf(20, { can_delete_branch: false })]));
  merge();
  expect(screen.getByText("Merging !20 and keeping the branch")).toBeVisible();
});

it("closes and returns at once after the box was turned", async () => {
  const { decide } = await open(first, second);
  fireEvent.click(box());
  fireEvent.click(card().getByRole("button", { name: "Close merge request" }));
  await wait();
  fireEvent.click(box());
  const field = card().getByLabelText("Return to agent with a comment");
  fireEvent.change(field, { target: { value: "Rename it" } });
  fireEvent.keyDown(field, { key: "Enter" });
  await wait(5000);
  expect(decide.mock.calls.map(call => call[2].action)).toEqual(["close", "return"]);
});

it("does not bring the box back to the card it left", async () => {
  const { serve, decide } = await open(cardOf(20, { delete_branch: true }), second);
  await serve(listOf([cardOf(20, { can_delete_branch: false }), second]));
  await serve(listOf([cardOf(20, { delete_branch: true }), second]));
  noBox();
  expect(front().querySelector(".merge-branch-gone")).toBeInTheDocument();
  expect(mergeButton()).toHaveAccessibleName("Merge");
  await wait(600);
  key("3");
  merge();
  await wait();
  expect(decide.mock.calls[0][2]).toMatchObject({ action: "merge" });
});

it("says the new words on Merge after the key, but not after a click", async () => {
  const { serve } = await open(first, second);
  const said = () => document.querySelector("[data-merge-words]")!;
  expect(said()).toHaveAttribute("aria-live", "polite");
  await wait(600);
  key("3");
  expect(said().textContent).toBe("Merge & delete branch");
  key("3");
  expect(said().textContent).toBe("Merge");
  fireEvent.click(box());
  expect(said()).toBeEmptyDOMElement();
  fireEvent.click(box());
  key("3");
  expect(said().textContent).toBe("Merge & delete branch");
  key("ArrowDown");
  expect(said()).toBeEmptyDOMElement();
  key("ArrowUp");
  expect(said()).toBeEmptyDOMElement();
  await wait(600);
  key("3");
  expect(said().textContent).toBe("Merge");
  await serve(listOf([cardOf(20, { can_delete_branch: false }), second]));
  expect(said()).toBeEmptyDOMElement();
});

it("does not hold Merge back on the next card", async () => {
  await open(first, second);
  fireEvent.click(box());
  key("ArrowDown");
  merge();
  expect(screen.getByText("Merging !21 and keeping the branch")).toBeVisible();
});

it("passes the focus of the box that went away to the checks", async () => {
  const { serve } = await open(first);
  box().focus();
  await serve(listOf([cardOf(20, { can_delete_branch: false })]));
  expect(card().getByRole("button", { name: /Tests passed/ })).toHaveFocus();
});

it("has no box when the connected token only reads", async () => {
  await open(cardOf(20, { can_decide: false }));
  noBox();
  expect(front().querySelector(".merge-branch-gone")).toBeNull();
  expect(card().getByRole("link", { name: "Open in GitLab" })).toBeVisible();
});

it("closes the same way whatever the box says", async () => {
  const { decide } = await open(on);
  fireEvent.click(card().getByRole("button", { name: "Close merge request" }));
  await wait();
  expect(decide.mock.calls[0][2]).toMatchObject({ action: "close" });
});

it("names a pull request on GitHub", async () => {
  await open(cardOf(20, { host: "github" }));
  expect(card().getByRole("button", { name: "Close pull request" })).toBeVisible();
});

it("has no box when the branch cannot be deleted", async () => {
  const { decide } = await open(cardOf(20, { can_delete_branch: false }));
  noBox();
  expect(keys().textContent).toBe("1–2 choose");
  expect(mergeButton()).toHaveAccessibleName("Merge");
  expect(mergeButton()).toHaveTextContent(/^2Merge$/);
  await wait(600);
  key("3");
  key("2");
  await wait();
  expect(decide).toHaveBeenCalledOnce();
  expect(decide.mock.calls[0][2]).toMatchObject({ action: "merge" });
});

it("shows an unchecked box to an older server", async () => {
  await open(ready);
  expect(box()).not.toBeChecked();
});

it("keeps the box of the shown card, but not of the next one, when the list changes", async () => {
  const { serve } = await open(first, second);
  await serve(listOf([cardOf(20, { delete_branch: true }), on]));
  expect(box()).not.toBeChecked();
  key("ArrowDown");
  expect(box()).toBeChecked();
  key("ArrowUp");
  expect(box()).toBeChecked();
});

it("keeps what was turned on a card that was left", async () => {
  await open(first, second);
  fireEvent.click(box());
  key("ArrowDown");
  expect(box()).not.toBeChecked();
  key("ArrowUp");
  expect(box()).toBeChecked();
});

it("takes the box away in its place when the branch turns out to stay", async () => {
  const { serve, decide } = await open(cardOf(20, { delete_branch: true }));
  await serve(listOf([cardOf(20, { can_delete_branch: false })]));
  noBox();
  expect(front().querySelector(".merge-branch-gone")).toBeInTheDocument();
  expect(mergeButton()).toHaveAccessibleName("Merge");
  expect(keys()).not.toHaveTextContent("delete branch");
  await wait(600);
  key("3");
  merge();
  await wait();
  expect(decide.mock.calls[0][2]).toMatchObject({ action: "merge" });
});

it.each([
  ["the same repository", {}, true],
  ["another repository", { project: "team/web" }, false],
  ["the same path on GitHub", { host: "github" as const }, false],
  ["an older server", { project: undefined }, false],
])("opens the next card before the fresh list: %s", async (_, change, checked) => {
  await open(first, cardOf(21, change));
  await turn();
  merge();
  expect(front()).toHaveAccessibleName("Request 21");
  expect((box() as HTMLInputElement).checked).toBe(checked);
});

it("follows the list once it knows the decision, even while that decision waits", async () => {
  const third = cardOf(22);
  const { decide, serve } = await open(first, second, third);
  await turn();
  merge();
  await wait();
  expect(box()).toBeChecked();
  // The first waits for GitLab. Later a phone merged the second and kept its branch.
  const pending = (question: MergeQuestion, change: object) =>
    ({ ...question, action: { ...pendingMerge().action, number: question.number, ...change } });
  await serve({ ...listOf([third]), pending: [
    pending(first, { action_id: decide.mock.calls[0][3], action: "merge_delete_branch", waiting_since: "2026-12-25T11:00:05.000Z" }),
    pending(second, { action_id: "phone", action: "merge", undo_until: "2026-12-25T11:00:30.000Z" }),
  ] });
  expect(front()).toHaveAccessibleName("Request 22");
  expect(box()).not.toBeChecked();
});

it("returns the box as the user left it after Undo, and the others as they were", async () => {
  await open(first, second);
  await turn();
  merge();
  expect(box()).toBeChecked();
  undo();
  await wait();
  expect(front()).toHaveAccessibleName("Request 20");
  expect(box()).toBeChecked();
  key("ArrowDown");
  expect(box()).not.toBeChecked();
});

it("keeps the box of a refused decision", async () => {
  const { decide } = await open(first);
  decide.mockRejectedValueOnce(refusal(409, "merge_refused", "GitLab did not merge it"));
  await turn();
  merge();
  await wait(500);
  expect(card().getByRole("alert")).toBeVisible();
  expect(box()).toBeChecked();
});

it("counts a decision whose reply was lost", async () => {
  const { decide } = await open(first, second);
  decide.mockRejectedValueOnce(new TypeError("Failed to fetch"));
  await turn();
  merge();
  await wait(500);
  // Leave the next card and open it again, now that nothing is on its way.
  key("ArrowUp");
  expect(card().getByRole("alert")).toHaveTextContent(/could not confirm/);
  key("ArrowDown");
  expect(front()).toHaveAccessibleName("Request 21");
  expect(box()).toBeChecked();
});

it("forgets the box with its card", async () => {
  const { serve } = await open(first, second);
  fireEvent.click(box());
  await serve(listOf([second]));
  await serve(listOf([first]));
  expect(box()).not.toBeChecked();
});

it("does not turn while another decision is under way", async () => {
  const { serve } = await open(first);
  fireEvent.change(card().getByLabelText("Return to agent with a comment"), { target: { value: "Wait" } });
  await serve({ ...listOf([]), pending: [{ ...pendingMerge("executing"), ...first, action: pendingMerge("executing").action }] });
  expect(box()).toBeDisabled();
  await wait(600);
  fireEvent.pointerDown(front());
  fireEvent.keyDown(window, { key: "3" });
  expect(box()).not.toBeChecked();
});
