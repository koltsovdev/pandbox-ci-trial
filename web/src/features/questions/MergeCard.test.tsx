// @vitest-environment jsdom
import "@testing-library/jest-dom/vitest";
import { act, cleanup, fireEvent, screen, within } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { api, type MergeQuestion } from "../../api";
import { card, closedOf, drafts, front, jobOf, later, limit, listOf, pendingMerge, ready as merge, refusal, renderQuestions, serverTime, wait } from "./questions.test.fixtures";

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

const pull = withMerge({
  host: "github", iid: 68, url: "https://github.com/team/api/pull/68", merge_method: "squash",
  pipeline: { ...merge.merge.pipeline!, id: 1798407913000, url: "https://github.com/team/api/pull/68/checks" },
});

it("shows GitHub checks and the merge method, and keeps the pull number on Undo", async () => {
  const page = renderQuestions({ open: [pull] });
  page.pipeline.mockResolvedValue({ jobs: [lint], more: true });
  await page.ready();
  expect(card().getByRole("link", { name: "#68 in GitHub" })).toHaveAttribute("href", pull.merge.url);
  expect(card().getByText("Squash")).toBeVisible();
  press(/Checks passed, 1 optional failed/);
  const checks = within(card().getByRole("region", { name: "Checks" }));
  expect(checks.getByRole("link", { name: "Checks" })).toHaveAttribute("href", pull.merge.pipeline!.url);
  expect(checks.getByText("GitHub has more checks.")).toBeVisible();
  press(/lint/);
  expect(card().getByRole("link", { name: "GitHub" })).toHaveAttribute("href", lint.url);
  expect(front()).not.toHaveTextContent(/GitLab|pipeline|1798407913000/i);
  press("Merge");
  expect(screen.getByText("Merging #68 and keeping the branch")).toBeVisible();
  fireEvent.click(screen.getByRole("button", { name: /^Undo/ }));
  await wait();
  expect(page.undoMerge).toHaveBeenCalledOnce();
});

it.each([
  [merge, "No pipeline", "Open in GitLab", "Checking with GitLab"],
  [pull, "No checks", "Open in GitHub", "Checking with GitHub"],
] as const)("names the host on a read-only card without checks: %s", async (question, empty, link, checking) => {
  const cardData = withMerge({ ...question.merge, pipeline: undefined, can_decide: false,
    merge_method: question.merge.host ? "rebase" : undefined });
  const { serve } = await open(cardData, []);
  expect(card().getByText(empty)).toBeVisible();
  expect(card().getByRole("link", { name: link })).toHaveAttribute("href", question.merge.url);
  expect(Boolean(card().queryByText("Rebase"))).toBe(Boolean(question.merge.host));
  await serve({ ...listOf([]), pending: [{ ...cardData, action: pendingMerge("checking").action }] });
  expect(card().getByText(checking)).toBeVisible();
});

it.each([
  [merge, "The merge request changed or its pipeline runs again. Nothing was done.", "GitLab"],
  [pull, "The pull request changed or its checks run again. Nothing was done.", "GitHub"],
] as const)("names the request and its host when a decision fails: %s", async (question, changed, site) => {
  const { decide } = await open(question, []);
  decide.mockRejectedValueOnce(refusal(409, "merge_request_changed"));
  press("Merge");
  await wait(5000);
  expect(card().getByRole("alert")).toHaveTextContent(changed);
  decide.mockRejectedValueOnce(refusal(403, "gitlab_forbidden"));
  press("Merge");
  await wait(5000);
  expect(card().getByRole("alert")).toHaveTextContent(`${site} does not let the connected token do this. Nothing was done.`);
});

it.each([
  ["Merge", 2, "Merging !12 and keeping the branch", "merge"],
  ["Merge & delete branch", 3, "Merging !12 and deleting the branch", "merge_delete_branch"],
  ["Close", 1, "Closing !12", "close"],
])("%s can be undone, then goes with the comment", async (name, _, label, action) => {
  const { decide, undoMerge } = await open();
  fireEvent.change(field(), { target: { value: "Thanks" } });
  press(name);
  expect(screen.getByText(label)).toBeVisible();
  fireEvent.click(screen.getByRole("button", { name: /^Undo/ }));
  await wait(10_000);
  expect(decide).toHaveBeenCalledOnce();
  expect(undoMerge).toHaveBeenCalledWith("c1", 20, decide.mock.calls[0][3]);
  expect(field()).toHaveValue("Thanks");
  press(name);
  await wait(5000);
  expect(decide).toHaveBeenCalledWith("c1", 20, { action, sha: "head", target_branch: "main", text: "Thanks" }, expect.any(String));
});

it("returns the merge request with a comment", async () => {
  const { decide } = await open();
  fireEvent.change(field(), { target: { value: "Rename it" } });
  fireEvent.keyDown(field(), { key: "Enter" });
  expect(screen.getByText("Returning !12 to umbriel: Rename it")).toBeVisible();
  await wait(5000);
  expect(decide).toHaveBeenCalledWith("c1", 20, { action: "return", sha: "head", target_branch: "main", text: "Rename it" }, expect.any(String));
});

it.each([
  ["1", "Close", "close"], ["2", "Merge", "merge"], ["3", "Merge & delete branch", "merge_delete_branch"],
])("decides with %s and cancels with Escape", async (key, name, action) => {
  const { decide, undoMerge } = await open();
  const button = card().getByRole("button", { name });
  expect(button).toHaveAttribute("aria-keyshortcuts", key);
  expect(within(button).getByText(key)).toHaveAttribute("aria-hidden", "true");
  expect(screen.getByText(/choose/, { selector: ".deck-keys" })).toHaveTextContent("1–3 choose");
  await wait(600);
  fireEvent.keyDown(window, { key });
  expect(decide).toHaveBeenCalledWith("c1", 20, { action, sha: "head", target_branch: "main", text: "" }, expect.any(String));
  await wait();
  fireEvent.keyDown(window, { key: "Escape" });
  await wait();
  expect(undoMerge).toHaveBeenCalledWith("c1", 20, decide.mock.calls[0][3]);
});

it("pages through Return comments and guards the newly shown decision", async () => {
  const { ready, decide } = renderQuestions({ open: [limit, merge] });
  await ready();
  await wait(600);
  const input = card().getByLabelText("Your own answer");
  act(() => input.focus());
  fireEvent.keyDown(input, { key: "ArrowDown" });
  fireEvent.keyDown(window, { key: "1" });
  expect(decide).not.toHaveBeenCalled();
  act(() => field().focus());
  fireEvent.change(field(), { target: { value: "Review this" } });
  fireEvent.keyDown(field(), { key: "ArrowUp" });
  expect(front()).toHaveAccessibleName(limit.question);
  fireEvent.keyDown(window, { key: "ArrowDown" });
  expect(field()).toHaveValue("Review this");
  await wait(600);
  fireEvent.keyDown(window, { key: "2" });
  expect(decide.mock.calls[0][2]).toMatchObject({ action: "merge", text: "Review this" });
  await wait();
});

it("keeps a run of answers from closing the next merge request", async () => {
  const { ready, answer, decide } = renderQuestions({ open: [limit, { ...later, blocks_task: true }, merge] });
  await ready();
  await wait(1000);
  for (let i = 0; i < 3; i++) fireEvent.keyDown(window, { key: "1" });
  expect(answer).toHaveBeenCalledTimes(2);
  expect(front()).toHaveAccessibleName(merge.question);
  await wait(599);
  fireEvent.keyDown(window, { key: "1" });
  expect(decide).not.toHaveBeenCalled();
  await wait(1);
  fireEvent.keyDown(window, { key: "1" });
  expect(decide).toHaveBeenCalledOnce();
  await wait();
});

it.each([{ sha: "new" }, { target_branch: "release" }])("guards the revised decision after %o", async change => {
  const { serve, decide } = await open();
  await wait(600);
  await serve(listOf([withMerge(change)]));
  await wait(599);
  fireEvent.keyDown(window, { key: "2" });
  expect(decide).not.toHaveBeenCalled();
  await wait(1);
  fireEvent.keyDown(window, { key: "2" });
  expect(decide.mock.calls[0][2]).toMatchObject(change);
  await wait();
});

it("ignores repeated or modified digits, arrows and digits in a Return comment", async () => {
  const { decide } = await open();
  await wait(600);
  for (const extra of [{ repeat: true }, { shiftKey: true }, { ctrlKey: true }, { metaKey: true }, { altKey: true }, { isComposing: true }])
    fireEvent.keyDown(window, { key: "2", ...extra });
  for (const key of ["0", "4", "ArrowLeft", "ArrowRight"]) fireEvent.keyDown(window, { key });
  act(() => field().focus());
  expect(fireEvent.keyDown(field(), { key: "1" })).toBe(true);
  expect(decide).not.toHaveBeenCalled();
});

it("leaves the decision to GitLab when the token only reads", async () => {
  const { decide } = await open(withMerge({ can_decide: false }));
  expect(card().getByRole("link", { name: "Open in GitLab" })).toHaveAttribute("href", merge.merge.url);
  expect(card().queryByRole("button", { name: "Merge" })).toBeNull();
  expect(field()).toBeVisible();
  await wait(600);
  fireEvent.keyDown(window, { key: "2" });
  expect(decide).not.toHaveBeenCalled();
  expect(screen.queryByText(/choose/, { selector: ".deck-keys" })).toBeNull();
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

it.each([
  ["Checks waiting for approval", pull, "manual", "▶"],
  ["Passed, manual jobs waiting", merge, "passed", "✓"],
] as const)("shows manual jobs on a phone as %s", async (label, question, kind, sign) => {
  const data = withMerge({ ...question.merge, pipeline: { ...question.merge.pipeline!, status: "manual", optional_failed: 0 } });
  const page = renderQuestions({ open: [data], phone: true });
  page.pipeline.mockResolvedValue({ jobs: [
    jobOf({ name: "publish", stage: "deploy", status: "manual" }),
    jobOf({ name: "approve", stage: "test", status: "manual" }),
    jobOf({ name: "lint", stage: "test", status: "failed", optional: true }),
  ], more: false });
  await page.ready();
  await wait();
  const line = card().getByRole("button", { name: `${label} · 26 min` });
  expect(line).toHaveAttribute("data-kind", kind);
  expect(line).toHaveTextContent(sign);
  fireEvent.click(line);
  const deploy = card().getByText("deploy", { selector: "summary" });
  expect(deploy).toHaveAttribute("data-kind", kind);
  expect(deploy).toHaveTextContent(sign);
  expect(card().getByText("test", { selector: "summary" })).toHaveTextContent("!");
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
  { reason: refusal(409, "decision_in_progress"), bar: "A decision was not carried out.", text: "Another decision about this merge request is being carried out. Nothing more was done." },
  { reason: refusal(409, "merge_refused", "GitLab did not close it"), bar: "A decision was not carried out.", text: "GitLab did not close it." },
  { reason: new TypeError("Failed to fetch"), bar: "A decision may not have been carried out.", text: /could not confirm/ },
])("says beside another card: $bar", async ({ reason, bar, text }) => {
  const { decide, ready, questions } = renderQuestions({ open: [merge, later] });
  decide.mockRejectedValue(reason);
  await ready();
  press("Close");
  expect(screen.getByRole("status")).toHaveTextContent("Decision taken.");
  await wait(5000);
  expect(questions.mock.calls.length).toBeGreaterThan(1);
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
  const click = () => fireEvent.click(card().getByRole("button", { name: /^Merge$|Refuse at once/ }), { detail: 1 });
  click();
  await wait(500);
  expect(front()).toHaveAccessibleName(next.question);
  click();
  expect(front()).toHaveAccessibleName(next.question);
  expect(decide).toHaveBeenCalledTimes(first === limit ? 0 : 1);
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
    await wait();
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

it("keeps a refused Return comment after the conflicting decision succeeds", async () => {
  const { decide, serve } = await open();
  const conflict = refusal(409, "decision_in_progress");
  Object.assign(conflict.body, { action: pendingMerge().action, server_time: serverTime });
  decide.mockRejectedValueOnce(conflict);
  fireEvent.change(field(), { target: { value: "My review" } });
  press("Send");
  await wait(600);
  expect(decide.mock.calls[0][2].action).toBe("return");
  await serve(listOf([]));
  expect(card().getByText("My review")).toBeVisible();
  expect(card().getByRole("button", { name: "Dismiss" })).toBeVisible();
});

it("does not interrupt typing on another card when a delayed Undo returns a merge request", async () => {
  const { ready, serve, questions, decide, answer } = renderQuestions({ open: [later] });
  await ready();
  const remote = pendingMerge();
  await serve({ ...listOf([later]), pending: [remote] });
  let finish!: () => void;
  vi.spyOn(api, "undoQuestionAction").mockImplementationOnce(() => new Promise(resolve => {
    finish = () => resolve({ action: { ...remote.action, state: "cancelled", can_undo: false }, server_time: serverTime });
  }));
  fireEvent.click(screen.getByRole("button", { name: /^Undo/ }));
  const input = card().getByLabelText("Your own answer");
  act(() => input.focus());
  fireEvent.keyDown(input, { key: "A" });
  fireEvent.change(input, { target: { value: "A" } });
  questions.mockResolvedValue(listOf([merge, later]));
  await act(async () => finish());
  await wait(700);
  expect(input).toHaveFocus();
  for (const key of ["2", "3"]) fireEvent.keyDown(document.activeElement!, { key });
  fireEvent.change(input, { target: { value: "A23" } });
  expect(front()).toHaveAccessibleName(later.question);
  expect(input).toHaveValue("A23");
  expect(decide).not.toHaveBeenCalled();
  expect(answer).not.toHaveBeenCalled();
  fireEvent.keyDown(input, { key: "ArrowUp" });
  expect(front()).toHaveAccessibleName(merge.question);
});

it.each(["Escape", "Tab", "pointer"])("blocks decisions after the edited card disappears until %s", async exit => {
  const { ready, serve, decide } = renderQuestions({ open: [limit, merge] });
  await ready();
  const input = card().getByLabelText("Your own answer");
  act(() => input.focus());
  fireEvent.keyDown(input, { key: "A" });
  fireEvent.change(input, { target: { value: "A" } });
  fireEvent.pointerDown(input);
  await serve(listOf([merge], [closedOf(limit, { state: "answered", answer: "A" })]));
  expect(front()).toHaveAccessibleName(merge.question);
  await wait(700);
  fireEvent.keyDown(window, { key: "2" });
  expect(decide).not.toHaveBeenCalled();
  if (exit === "pointer") fireEvent.pointerDown(front());
  else fireEvent.keyDown(window, { key: exit });
  fireEvent.keyDown(window, { key: "2" });
  expect(decide).toHaveBeenCalledOnce();
  await wait();
});

it("protects an empty focused field until a pointer press outside it", async () => {
  const { ready, serve, decide } = renderQuestions({ open: [limit, merge] });
  await ready();
  act(() => card().getByLabelText("Your own answer").focus());
  await serve(listOf([merge], [closedOf(limit, { state: "withdrawn" })]));
  await wait(700);
  fireEvent.keyDown(window, { key: "2" });
  expect(decide).not.toHaveBeenCalled();
  fireEvent.pointerDown(front());
  fireEvent.keyDown(window, { key: "2" });
  expect(decide).toHaveBeenCalledOnce();
  await wait();
});

it.each([later, merge])("releases the answer keys after submitting with Enter before $question", async next => {
  const { ready, answer, decide } = renderQuestions({ open: [limit, next] });
  await ready();
  const input = card().getByLabelText("Your own answer");
  act(() => input.focus());
  fireEvent.change(input, { target: { value: "A" } });
  fireEvent.keyDown(input, { key: "Enter" });
  expect(answer).toHaveBeenCalledOnce();
  fireEvent.keyDown(window, { key: "2" });
  if (next === merge) {
    expect(decide).not.toHaveBeenCalled();
    await wait(600);
    fireEvent.keyDown(window, { key: "2" });
    expect(decide).toHaveBeenCalledOnce();
  } else expect(answer).toHaveBeenCalledTimes(2);
  await wait();
});

it("keeps a different local comment as missed after another device finishes merging", async () => {
  const { serve } = await open();
  fireEvent.change(field(), { target: { value: "Please review my note" } });
  for (const state of ["pending", "executing"] as const) {
    await serve({ ...listOf([]), pending: [pendingMerge(state)] });
    expect(field()).toBeEnabled();
    fireEvent.change(field(), { target: { value: "Please review my note " + state } });
  }
  await serve(listOf([]));
  expect(card().getByText("Please review my note executing")).toBeVisible();
  expect(card().getByRole("button", { name: "Dismiss" })).toBeVisible();
});

it("does not bring back a submitted decision during execution or mark its comment as missed", async () => {
  const { serve, decide } = await open();
  fireEvent.change(field(), { target: { value: "Ready" } });
  press("Merge");
  await wait(600);
  const pending = pendingMerge("executing");
  pending.action.action_id = decide.mock.calls[0][3];
  pending.action.text = "Ready";
  await serve({ ...listOf([]), pending: [pending] });
  expect(screen.queryByRole("article")).toBeNull();
  await serve(listOf([]));
  expect(screen.queryByRole("article")).toBeNull();
});

it("keeps the late Undo notice while a pending decision executes and leaves the list", async () => {
  const { serve } = await open();
  const pending = pendingMerge();
  await serve({ ...listOf([]), pending: [pending] });
  const expired = refusal(409, "undo_expired");
  Object.assign(expired.body, { action: { ...pending.action, can_undo: false }, server_time: pending.action.undo_until });
  vi.spyOn(api, "undoQuestionAction").mockRejectedValueOnce(expired);
  fireEvent.click(screen.getByRole("button", { name: /^Undo/ }));
  await wait();
  const expectNotice = () => {
    expect(screen.getByRole("alert")).toHaveTextContent("Too late to undo. The decision was already sent.");
    expect(screen.queryByRole("button", { name: /^Undo/ })).toBeNull();
  };
  expectNotice();
  await serve({ ...listOf([]), pending: [pendingMerge("executing")] });
  expectNotice();
  await serve(listOf([]));
  expectNotice();
});

it("shows the conflicting decision and cancels it by action ID, leaving the local comment", async () => {
  const { decide, undoMerge } = await open();
  const conflict = refusal(409, "decision_in_progress");
  const action = pendingMerge().action;
  Object.assign(conflict.body, { action, server_time: serverTime });
  decide.mockRejectedValueOnce(conflict);
  const byId = vi.spyOn(api, "undoQuestionAction").mockResolvedValue({
    action: { ...action, state: "cancelled", can_undo: false }, server_time: serverTime,
  });
  fireEvent.change(field(), { target: { value: "My comment" } });
  press("Close");
  await wait(500);
  expect(screen.getByText(/On another device:/)).toHaveTextContent("Merging !12 and keeping the branch");
  expect(screen.queryByRole("alert")).toBeNull();
  fireEvent.keyDown(window, { key: "Escape" });
  expect(byId).not.toHaveBeenCalled();
  fireEvent.click(screen.getByRole("button", { name: /^Undo/ }));
  await wait();
  expect(byId).toHaveBeenCalledWith("c1", "decision");
  expect(undoMerge).not.toHaveBeenCalled();
  expect(field()).toHaveValue("My comment");
});

it.each(["pending", "executing", "checking"] as const)("allows inspection and editing but no decision while %s", async state => {
  const { serve, decide } = await open();
  const pending = { ...listOf([]), pending: [pendingMerge(state)] };
  await serve(pending);
  if (state === "checking") expect(card().getByText("Checking with GitLab")).toBeVisible();
  else expect(screen.queryByRole("article")).toBeNull();
  await serve(listOf([merge]));
  fireEvent.change(field(), { target: { value: "Please check this" } });
  await serve(pending);
  expect(front()).toHaveAccessibleName(merge.question);
  expect(field()).toHaveValue("Please check this");
  expect(field()).toBeEnabled();
  fireEvent.keyDown(field(), { key: "Enter" });
  press(/Tests passed/);
  press(/lint/);
  press(/Leak/);
  expect(card().getByText("It is never closed. Really.")).toBeVisible();
  expect(card().getByTitle("Open chat")).toBeEnabled();
  expect(card().getByRole("link", { name: /!12 in GitLab/ })).toHaveAttribute("href", merge.merge.url);
  expect(front().querySelector(".deck-option-number, [aria-keyshortcuts]")).toBeNull();
  await wait(600);
  fireEvent.pointerDown(front());
  expect(fireEvent.keyDown(window, { key: "2" })).toBe(true);
  for (const name of ["Close", "Merge", "Merge & delete branch", "Send"]) {
    expect(card().getByRole("button", { name })).toBeDisabled();
  }
  if (state !== "pending") expect(screen.queryByRole("button", { name: /^Undo/ })).toBeNull();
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

it.each([
  ["outcome_unconfirmed", "GitLab did not confirm the decision. Check the merge request in GitLab before deciding again."],
  ["decision_expired", "The decision expired before it could be sent to GitLab. Check the merge request and decide again."],
  ["merge_request_changed", "The merge request changed or was decided in GitLab. Check its current state."],
])("returns a failed decision for a fresh choice after %s", async (code, reason) => {
  const { serve, decide } = await open();
  fireEvent.change(field(), { target: { value: "My review" } });
  press("Merge");
  await wait(600);
  const key = decide.mock.calls[0][3];
  const last_action = { ...pendingMerge().action, action_id: key, state: "failed" as const, can_undo: false,
    reason_code: code, reason, text: "My review" };
  await serve(listOf([{ ...merge, last_action }]));
  expect(card().getByRole("alert").textContent).toBe(reason);
  if (code === "outcome_unconfirmed") expect(front()).not.toHaveTextContent(/not carried out|not sent/i);
  expect(field()).toHaveValue("My review");
  expect(card().queryByRole("button", { name: "Try again" })).toBeNull();
  expect(decide).toHaveBeenCalledOnce();
  press("Merge");
  expect(decide.mock.calls[1][3]).not.toBe(key);
  await wait();
});

it.each([{ target_branch: "release" }, { sha: "next" }])("requires a fresh decision after an in-place change to %o", async change => {
  const { decide, serve } = await open();
  decide.mockRejectedValueOnce(new TypeError("Lost response"));
  press("Merge");
  await wait(600);
  expect(card().getByRole("button", { name: "Try again" })).toBeVisible();
  await serve(listOf([withMerge(change)]));
  expect(card().queryByRole("button", { name: "Try again" })).toBeNull();
  expect(card().getByRole("alert")).toHaveTextContent(/changed.*decide again/i);
  expect(decide).toHaveBeenCalledOnce();
  press("Merge");
  expect(decide.mock.calls[1][2]).toMatchObject(change);
  expect(decide.mock.calls[1][3]).not.toBe(decide.mock.calls[0][3]);
  await wait();
});

it("checks a lost decision with its original key and payload even after editing the comment", async () => {
  const { decide } = await open();
  decide.mockRejectedValueOnce(new TypeError("Lost response"));
  fireEvent.change(field(), { target: { value: "Original comment" } });
  press("Send");
  await wait(600);
  fireEvent.change(field(), { target: { value: "Updated comment" } });
  expect(card().getByRole("alert")).toHaveTextContent("Original comment");
  press("Try again");
  expect(decide).toHaveBeenCalledTimes(2);
  expect(decide.mock.calls[1]).toEqual(decide.mock.calls[0]);
  await wait();
});
