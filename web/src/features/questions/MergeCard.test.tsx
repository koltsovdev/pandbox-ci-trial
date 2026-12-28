// @vitest-environment jsdom
import "@testing-library/jest-dom/vitest";
import { act, cleanup, fireEvent, screen, within } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import type { MergeQuestion } from "../../api";
import { card, drafts, front, jobOf, later, limit, listOf, ready as merge, refusal, renderQuestions, wait } from "./questions.test.fixtures";

const press = (name: string | RegExp) => fireEvent.click(card().getByRole("button", { name }));
const field = () => card().getByLabelText("Return to agent with a comment");
const withMerge = (change: Partial<MergeQuestion["merge"]>): MergeQuestion => ({ ...merge, merge: { ...merge.merge, ...change } });

const finding = (severity: string, title: string, rest = "") => ({ severity, description: `P2 · ${title}${rest}`, path: "src/a.go", line: 7, url: "https://gitlab.example/a.go#L7" });
const lint = jobOf({ name: "lint", status: "failed", optional: true, code_quality: { unreadable: false, more: 1, findings: [
  finding("critical", "Leak", "\nProblem: It is never closed.\nReally.\nImpact: Memory grows.\nEvidence: Line 7."),
  finding("major", "Slow"), finding("minor", "Name"), finding("minor", "Comment"),
] } });

afterEach(() => {
  cleanup();
  vi.useRealTimers();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

async function open(card: MergeQuestion = merge, jobs = [lint]) {
  const page = renderQuestions({ open: [card] });
  page.pipeline.mockResolvedValue({ jobs, more: false });
  await page.ready();
  await wait();
  return page;
}

it("shows what was done, its facts and its checks", async () => {
  await open();
  expect(front()).toHaveAccessibleName(merge.question);
  for (const text of ["Ready to merge", "What changes", merge.merge.done, "How it was tested", merge.merge.checked, "What to look at", merge.merge.attention,
    "11 files · +390 −42", "feat/retry → main"]) expect(card().getByText(text)).toBeVisible();
  expect(card().getByRole("link", { name: /!12 in GitLab/ })).toHaveAttribute("href", merge.merge.url);
  expect(card().getByRole("button", { name: /Tests passed, 1 optional failed · 26 min/ })).toBeVisible();
});

it.each([
  ["Merge", 2, "Merging !12 and keeping the branch", "merge"],
  ["Merge & delete branch", 3, "Merging !12 and deleting the branch", "merge_delete_branch"],
  ["Close", 1, "Closing !12", "close"],
])("%s can be undone, then goes with the comment", async (name, _, label, action) => {
  const { decide } = await open();
  fireEvent.change(field(), { target: { value: "Thanks" } });
  press(name);
  expect(screen.getByText(label)).toBeVisible();
  fireEvent.click(screen.getByRole("button", { name: /^Undo/ }));
  await wait(10_000);
  expect(decide).not.toHaveBeenCalled();
  expect(field()).toHaveValue("Thanks");
  press(name);
  await wait(5000);
  expect(decide).toHaveBeenCalledWith("c1", 20, { action, sha: "head", text: "Thanks" }, expect.any(String));
});

it("returns the merge request with a comment", async () => {
  const { decide } = await open();
  fireEvent.change(field(), { target: { value: "Rename it" } });
  fireEvent.keyDown(field(), { key: "Enter" });
  expect(screen.getByText("Returning !12 to umbriel: Rename it")).toBeVisible();
  await wait(5000);
  expect(decide).toHaveBeenCalledWith("c1", 20, { action: "return", sha: "head", text: "Rename it" }, expect.any(String));
});

it("is not decided by the keys of a question", async () => {
  const { decide } = await open();
  for (const key of ["1", "2", "3", "ArrowLeft", "ArrowRight"]) fireEvent.keyDown(window, { key });
  await wait(10_000);
  expect(decide).not.toHaveBeenCalled();
  expect(front()).toHaveAccessibleName(merge.question);
});

it("leaves the decision to GitLab when the token only reads", async () => {
  await open(withMerge({ can_decide: false }));
  expect(card().getByRole("link", { name: "Open in GitLab" })).toHaveAttribute("href", merge.merge.url);
  expect(card().queryByRole("button", { name: "Merge" })).toBeNull();
  expect(field()).toBeVisible();
});

it("opens the pipeline by stages", async () => {
  await open(merge, [
    jobOf({ name: "build", stage: "build", seconds: 45 }), jobOf({ runs: 2 }), lint,
    jobOf({ name: "production", stage: "deploy", status: "manual", seconds: 0 }),
  ]);
  press(/Tests passed/);
  const pipeline = within(card().getByRole("region", { name: "Pipeline" }));
  expect(pipeline.getByText("45 s")).toBeVisible();
  expect(pipeline.getByText("6:14", { selector: "a *" })).toBeVisible();
  expect(pipeline.getByText("passed on run 2")).toBeVisible();
  expect(pipeline.getByText("failed, optional · 5 findings")).toBeVisible();
  expect(pipeline.getByRole("link", { name: /^.?unit/ })).toHaveAttribute("href", "https://gitlab.example/jobs/1");
  expect(pipeline.getByRole("link", { name: /#324/ })).toHaveAttribute("href", "https://gitlab.example/p/324");
  // The job with findings leads to them, and they unfold.
  expect(card().queryByText("Comment")).toBeNull();
  fireEvent.click(pipeline.getByRole("button", { name: /lint/ }));
  expect(card().getByText("Comment")).toBeVisible();
  press(/Tests passed/);
  expect(card().queryByRole("region", { name: "Pipeline" })).toBeNull();
});

it("shows the worst findings first and unfolds them", async () => {
  await open();
  expect(card().getByText("5 findings in lint")).toBeVisible();
  expect(card().getByText("1 critical")).toBeVisible();
  expect(card().getByText("2 minor")).toBeVisible();
  expect(card().queryByText("Comment")).toBeNull();
  press("2 more");
  expect(card().getByText("Comment")).toBeVisible();
  expect(card().getByText(/^1 more in/)).toBeVisible();
  press(/Leak/);
  expect(card().getByRole("link", { name: /src\/a\.go:7/ })).toHaveAttribute("href", "https://gitlab.example/a.go#L7");
  for (const text of ["Problem", "It is never closed. Really.", "Impact", "Memory grows.", "Evidence", "Line 7."]) expect(card().getByText(text)).toBeVisible();
  press(/Comment/);
  // What was opened among the first ones stays open.
  press("Collapse");
  expect(card().getByText("Memory grows.")).toBeVisible();
  expect(card().queryByText("Comment")).toBeNull();
  press(/Leak/);
  expect(front()).not.toHaveAttribute("data-unfolded");
});

it("opens one finding without the rest of the list", async () => {
  await open();
  press(/Leak/);
  expect(card().getByText("Memory grows.")).toBeVisible();
  expect(card().queryByText("Comment")).toBeNull();
  expect(card().getByRole("button", { name: "2 more" })).toHaveAttribute("aria-expanded", "false");
});

it("says that a passed pipeline waits for its manual jobs", async () => {
  await open(withMerge({ pipeline: { ...merge.merge.pipeline!, status: "manual", optional_failed: 0 } }), []);
  expect(card().getByRole("button", { name: /Passed, manual jobs waiting · 26 min/ })).toBeVisible();
  expect(card().queryByText(/Tests passed/)).toBeNull();
});

it.each([{ phone: true, open: [false, true], shown: 2 }, { phone: false, open: [true, true], shown: 3 }])(
  "opens the stages with a problem, phone: $phone", async ({ phone, open, shown }) => {
    const page = renderQuestions({ open: [merge], phone });
    page.pipeline.mockResolvedValue({ jobs: [jobOf({ name: "build", stage: "build" }), lint], more: false });
    await page.ready();
    await wait();
    expect(front().querySelectorAll(".merge-findings li")).toHaveLength(shown);
    expect(card().getByRole("button", { name: `${5 - shown} more` })).toBeVisible();
    press(/Tests passed/);
    const stages = Array.from(front().querySelectorAll<HTMLDetailsElement>(".merge-stages details"));
    expect(stages.map(stage => stage.open)).toEqual(open);
  });

it.each([
  { reason: refusal(409, "merge_refused", "GitLab did not close it"), bar: "A decision was not carried out.", text: "GitLab did not close it." },
  { reason: refusal(409, "decision_in_progress"), bar: "A decision was not carried out.", text: /Another decision about this merge request/ },
  { reason: new TypeError("Failed to fetch"), bar: "A decision may not have been carried out.", text: /could not confirm/ },
])("says beside another card: $bar", async ({ reason, bar, text }) => {
  const { decide, ready } = renderQuestions({ open: [merge, later] });
  decide.mockRejectedValue(reason);
  await ready();
  press("Close");
  expect(screen.getByRole("status")).toHaveTextContent("Decision taken.");
  await wait(5000);
  expect(screen.getByText(bar)).toBeVisible();
  fireEvent.click(screen.getByRole("button", { name: "Show" }));
  expect(card().getByRole("alert")).toHaveTextContent(text);
});

it("tells an unreadable report from one without findings", async () => {
  await open(merge, [jobOf({ name: "scan", status: "failed", optional: true, code_quality: { unreadable: true, findings: [], more: 0 } })]);
  expect(card().getByText("The findings of scan could not be read")).toBeVisible();
  cleanup();
  vi.restoreAllMocks();
  await open(merge, [jobOf({ name: "scan", status: "failed", optional: true, code_quality: { unreadable: false, findings: [], more: 0 } })]);
  expect(card().queryByText(/findings/)).toBeNull();
});

it("decides without the pipeline, which can be read again", async () => {
  const { pipeline, ready } = renderQuestions({ open: [merge] });
  pipeline.mockReturnValue(new Promise(() => {}));
  await ready();
  expect(card().getByText("Loading…")).toBeVisible();
  expect(card().getByRole("button", { name: "Merge" })).toBeEnabled();
  cleanup();
  vi.restoreAllMocks();
  const second = renderQuestions({ open: [merge] });
  second.pipeline.mockRejectedValue(new TypeError("Failed to fetch"));
  await second.ready();
  await wait();
  expect(card().getByText(/Could not read the pipeline/)).toBeVisible();
  expect(card().getByRole("button", { name: "Merge" })).toBeEnabled();
  second.pipeline.mockResolvedValue({ jobs: [lint], more: false });
  press("Retry");
  await wait();
  expect(card().getByText("5 findings in lint")).toBeVisible();
});

it("reads the pipeline once, when the card is the next one", async () => {
  const { pipeline, ready } = renderQuestions({ open: [limit, drafts, merge] });
  await ready();
  await wait();
  expect(pipeline).not.toHaveBeenCalled();
  for (const key of ["ArrowDown", "ArrowDown", "ArrowUp", "ArrowDown"]) {
    fireEvent.keyDown(window, { key });
    await wait();
    expect(pipeline).toHaveBeenCalledTimes(1);
  }
  expect(front()).toHaveAccessibleName(merge.question);
});

it("keeps what was typed when the merge request changes", async () => {
  const { serve } = await open();
  fireEvent.change(field(), { target: { value: "Rename it" } });
  await serve(listOf([]));
  expect(card().getByText("Changed before your answer")).toBeVisible();
  expect(card().getByText("Rename it")).toBeVisible();
  await serve(listOf([withMerge({ sha: "next" })]));
  expect(card().getByText("Ready to merge")).toBeVisible();
  expect(field()).toHaveValue("Rename it");
});

const second = { ...withMerge({ iid: 13 }), number: 21, question: "Second" };
it.each([
  { first: merge, next: second, reducedMotion: false }, { first: merge, next: second, reducedMotion: true },
  { first: merge, next: later, reducedMotion: false }, { first: limit, next: merge, reducedMotion: false },
])("a double click on $first.question does not decide $next.question, reduced motion: $reducedMotion", async ({ first, next, reducedMotion }) => {
  const { decide, answer, ready } = renderQuestions({ open: [first, next], reducedMotion });
  await ready();
  const click = () => press(/^Merge$|Refuse at once/);
  click();
  await wait(500);
  expect(front()).toHaveAccessibleName(next.question);
  click();
  expect(front()).toHaveAccessibleName(next.question);
  expect(decide).not.toHaveBeenCalled();
  expect(answer).toHaveBeenCalledTimes(first === limit ? 1 : 0);
  expect(screen.getByRole("button", { name: /^Undo/ })).toBeVisible();
  await wait(100);
  click();
  await wait(5000);
  expect([...decide.mock.calls, ...answer.mock.calls].map(call => call[1]).sort()).toEqual([first.number, next.number].sort());
});

it("a key answers the question after a merge request at once", async () => {
  const { answer, ready } = renderQuestions({ open: [merge, later] });
  await ready();
  press("Merge");
  await wait(50);
  fireEvent.keyDown(window, { key: "2" });
  await wait(5000);
  expect(answer.mock.calls.map(call => call.slice(1, 3))).toEqual([[later.number, { choice: 2, text: "" }]]);
});

it.each([
  { reason: "an undone decision", others: [second] }, { reason: "an undone decision", others: [] },
  { reason: "a new commit", others: [second] }, { reason: "a new commit", others: [] },
])("comes back folded after $reason, beside $others.length other cards", async ({ reason, others }) => {
  const { serve, ready } = renderQuestions({ open: [merge, ...others] });
  await ready();
  const line = () => card().getByRole("button", { name: /Tests passed/ });
  fireEvent.click(line());
  expect(line()).toHaveAttribute("aria-expanded", "true");
  if (reason === "a new commit") {
    await serve(listOf(others));
    await serve(listOf([withMerge({ sha: "next" }), ...others]));
    if (others.length) fireEvent.click(screen.getByRole("button", { name: "Previous question" }));
  } else {
    press("Merge");
    await wait(1000);
    fireEvent.click(screen.getByRole("button", { name: /^Undo/ }));
  }
  expect(front()).toHaveAccessibleName(merge.question);
  expect(front()).not.toHaveAttribute("data-unfolded");
  expect(line()).toHaveAttribute("aria-expanded", "false");
  if (others.length) {
    fireEvent.click(screen.getByRole("button", { name: "Next question" }));
    expect(front()).toHaveAccessibleName(second.question);
    fireEvent.keyDown(window, { key: "ArrowUp" });
    expect(front()).toHaveAccessibleName(merge.question);
    fireEvent.keyDown(window, { key: "ArrowDown" });
    expect(front()).toHaveAccessibleName(second.question);
    fireEvent.keyDown(window, { key: "ArrowUp" });
  }
  // It opens and folds again.
  fireEvent.click(line());
  expect(front()).toHaveAttribute("data-unfolded");
  fireEvent.click(line());
  expect(front()).not.toHaveAttribute("data-unfolded");
});

it.each(["executing", "checking", "unknown"])("keeps a pending merge decision read-only in state %s", async state => {
  const { ready, serve, decide } = renderQuestions({ open: [merge] });
  await ready();
  // An older tab can receive new kinds of actions after a server upgrade.
  const item = { ...merge, action: { kind: "merge_decision", state, action_id: "m1", can_undo: false } };
  const pending = { ...listOf([]), pending: [item] } as unknown as ReturnType<typeof listOf>;
  await serve(pending);
  expect(screen.getByText("All decided")).toBeVisible();
  expect(screen.queryByRole("button", { name: /^Undo/ })).toBeNull();
  await serve(listOf([merge]));
  fireEvent.change(field(), { target: { value: "Please check this" } });
  await serve(pending);
  expect(front()).toHaveAccessibleName(merge.question);
  expect(field()).toHaveValue("Please check this");
  expect(card().getByRole("button", { name: "Send" })).toBeDisabled();
  for (const button of card().getAllByRole("button")) expect(button).toBeDisabled();
  expect(screen.queryByRole("button", { name: /^Undo/ })).toBeNull();
  expect(decide).not.toHaveBeenCalled();
});

it("ignores a drag over Merge with the comment focused but accepts a fresh click", async () => {
  const { decide } = await open();
  const merge = card().getByRole("button", { name: "Merge" });
  act(() => field().focus());
  fireEvent.mouseDown(merge, { clientX: 10 });
  fireEvent.mouseMove(merge, { clientX: 16 });
  fireEvent.mouseUp(merge, { clientX: 16 });
  fireEvent.click(merge);
  expect(field()).toBeInTheDocument();
  expect(screen.queryByRole("button", { name: /^Undo/ })).toBeNull();
  fireEvent.mouseDown(merge, { clientX: 10 });
  fireEvent.mouseUp(merge, { clientX: 10 });
  fireEvent.click(merge);
  await wait(5000);
  expect(decide).toHaveBeenCalledOnce();
});

it("ignores the click ending a finding selection but accepts the next Merge press", async () => {
  const { decide } = await open();
  const title = card().getByText("Leak");
  Object.defineProperty(Range.prototype, "getClientRects", { configurable: true, value: () => [
    { left: 10, right: 80, top: 20, bottom: 38 },
  ] });
  fireEvent.mouseDown(title, { clientX: 12, clientY: 24 });
  Reflect.deleteProperty(Range.prototype, "getClientRects");
  const range = document.createRange();
  range.selectNodeContents(title);
  const selection = window.getSelection()!;
  selection.removeAllRanges();
  selection.addRange(range);
  fireEvent.mouseUp(title, { clientX: 55, clientY: 24 });
  fireEvent.click(title);
  expect(selection.toString()).toBe("Leak");
  expect(card().getByRole("button", { name: /Leak/ })).toHaveAttribute("aria-expanded", "false");
  const merge = card().getByRole("button", { name: "Merge" });
  fireEvent.mouseDown(merge);
  fireEvent.mouseUp(merge);
  fireEvent.click(merge);
  expect(selection.isCollapsed).toBe(true);
  await wait(5000);
  expect(decide).toHaveBeenCalledOnce();
});
