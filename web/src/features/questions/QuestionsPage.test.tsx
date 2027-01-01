// @vitest-environment jsdom
import "@testing-library/jest-dom/vitest";
import { act, cleanup, fireEvent, screen, within } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { api } from "../../api";
import { answerRoom } from "./answers";
import { card, closedOf, drafts, front, limit, listOf, pendingMerge, refusal, renderQuestions, session, wait } from "./questions.test.fixtures";

afterEach(() => {
  cleanup();
  vi.useRealTimers();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

const closed = (name: string) => within(screen.getByRole("article", { name }));

const illustrated = closedOf(limit, {
  state: "answered", choice: 1, images: [{ caption: "API limits", type: "image/png", width: 500, height: 400, size: 100 }],
});

it("retries an answered image on a temporary failure and marks a missing one unavailable", async () => {
  const fetch = vi.fn().mockResolvedValueOnce(new Response("{}", { status: 503 }))
    .mockResolvedValueOnce(new Response("{}", { status: 404 }));
  vi.stubGlobal("fetch", fetch);
  const { ready } = renderQuestions({ open: [], closed: [illustrated] });
  await ready();
  expect(fetch).not.toHaveBeenCalled();
  fireEvent.click(screen.getByRole("button", { name: "Answered" }));
  await ready();
  expect(fetch).toHaveBeenCalledWith("/v1/conversations/c1/questions/17/images/0?preview=thumb", expect.objectContaining({ cache: "no-store" }));
  fireEvent.click(closed(limit.question).getByRole("button", { name: "Retry API limits" }));
  await ready();
  expect(fetch).toHaveBeenCalledTimes(2);
  expect(closed(limit.question).getByRole("button", { name: "Image unavailable" })).toBeDisabled();
});

it("opens an answered thumbnail directly and drops the preview when its sandbox is deleted", async () => {
  vi.stubGlobal("fetch", vi.fn().mockResolvedValue(new Response(Uint8Array.of(137, 80, 78, 71, 13, 10, 26, 10))));
  const { ready, app } = renderQuestions({ open: [], closed: [illustrated] });
  await ready();
  fireEvent.click(screen.getByRole("button", { name: "Answered" }));
  await ready();
  fireEvent.click(closed(limit.question).getByRole("button", { name: "API limits" }));
  expect(screen.getByRole("dialog", { name: "API limits" })).toBeVisible();
  act(() => app.showSessions([{ ...session, id: "s2" }]));
  expect(screen.queryByRole("dialog")).toBeNull();
  expect(closed(limit.question).getByText("Image unavailable")).toBeVisible();
});

it("releases distant answered images only after closing the viewer and reloads them on return", async () => {
  const observed = new Map<Element, (visible: boolean) => void>();
  vi.stubGlobal("IntersectionObserver", class {
    private element?: Element;
    constructor(private readonly report: (entries: Partial<IntersectionObserverEntry>[]) => void) {}
    observe(element: Element) {
      this.element = element;
      observed.set(element, visible => this.report([{ target: element, isIntersecting: visible }]));
    }
    disconnect() { if (this.element) observed.delete(this.element); }
  });
  const read = vi.spyOn(api, "questionImage").mockResolvedValue(new Blob(["GIF89a"]));
  const { ready } = renderQuestions({ open: [], closed: [illustrated] });
  await ready();
  fireEvent.click(screen.getByRole("button", { name: "Answered" }));
  const thumb = closed(limit.question).getByRole("button", { name: "API limits" });
  const row = thumb.closest("[data-question-gallery]")!;
  const enter = async () => {
    act(() => { observed.get(row)!(true); observed.get(thumb)!(true); });
    await wait(200);
    expect(thumb.querySelector("img")).toBeInTheDocument();
  };
  await enter();
  fireEvent.click(thumb);
  await wait(200);
  act(() => observed.get(row)!(false));
  expect(screen.getByRole("img", { name: "API limits" })).toBeVisible();
  expect(read.mock.calls.map(call => call[4])).toEqual(["thumb", undefined]);
  fireEvent.click(screen.getByRole("button", { name: "Close" }));
  expect(thumb).toBeInTheDocument();
  expect(thumb.querySelector("img")).toBeNull();
  await enter();
  expect(read).toHaveBeenCalledTimes(3);
  act(() => observed.get(row)!(false));
  expect(thumb.querySelector("img")).toBeNull();

  // A request already on the wire can finish after the reader has scrolled past.
  let finish!: (file: Blob) => void;
  read.mockReturnValueOnce(new Promise(resolve => { finish = resolve; }));
  act(() => { observed.get(row)!(true); observed.get(thumb)!(true); });
  await wait(200);
  expect(read).toHaveBeenCalledTimes(4);
  act(() => observed.get(row)!(false));
  finish(new Blob(["GIF89a"]));
  await wait(200);
  expect(thumb.querySelector("img")).toBeNull();
  await enter();
  expect(read).toHaveBeenCalledTimes(5);
});

it("tells a decision from a withdrawn question and an answer that did not arrive", async () => {
  const { ready, onOpen } = renderQuestions({ open: [], closed: [
    closedOf(limit, { state: "answered", choice: 2, choice_label: "Slow down", answer: "Carefully", message_state: "failed" }),
    closedOf(drafts, { state: "answered", choice: 2, choice_label: "no" }),
    closedOf(limit, { number: 20, question: "Is the key valid?", state: "withdrawn", close_reason: "Found it in the code" }),
  ] });
  await ready();
  expect(screen.getByText("All decided")).toBeVisible();
  fireEvent.click(screen.getByRole("button", { name: "Answered" }));
  const answered = closed(limit.question);
  expect(answered.getByText("2. Slow down")).toHaveClass("question-decision");
  expect(answered.getByText("Carefully")).toBeVisible();
  expect(answered.getByText(/did not reach the agent/)).toBeVisible();
  fireEvent.click(answered.getByRole("button", { name: "Open chat" }));
  expect(onOpen).toHaveBeenCalledWith(session);
  expect(closed(drafts.question).getByText("No")).toHaveClass("question-decision");
  expect(closed("Is the key valid?").getByText("Closed by the agent: Found it in the code")).not.toHaveClass("question-decision");
  fireEvent.click(screen.getByRole("button", { name: "Open questions" }));
  expect(screen.getByText("All decided")).toBeVisible();
});

it("says where to turn questions on once no sandbox has them", async () => {
  const { ready, serve, app } = renderQuestions();
  await ready();
  // The questions of a deleted sandbox stay until the list is read again.
  act(() => app.showSessions([{ ...session, status: "deleted" }]));
  expect(front()).toHaveAccessibleName(limit.question);
  await serve(listOf([]));
  expect(app.state.available).toBe(false);
  expect(screen.getByText("Turn on “Ask you questions” when you create a sandbox.")).toBeVisible();
  expect(screen.queryByRole("button")).toBeNull();
  act(() => app.showSessions([{ ...session, asks_questions: false }, { ...session, id: "s2" }]));
  expect(screen.getByText("All decided")).toBeVisible();
});

it("keeps the cards and draft when a 200 response ends partway through the list", async () => {
  const { ready, questions, app } = renderQuestions({ open: [limit, drafts] });
  await ready();
  fireEvent.change(card().getByLabelText("Your own answer"), { target: { value: "Keep this draft" } });

  questions.mockRestore();
  vi.stubGlobal("fetch", vi.fn().mockResolvedValue(new Response('{"open":[', { status: 200 })));
  act(() => app.state.reload());
  await ready();

  expect(screen.getByRole("alert")).toHaveTextContent("Questions could not be loaded.");
  expect(app.state.list?.open).toEqual([limit, drafts]);
  expect(app.state.missed).toHaveLength(0);
  expect(front()).toHaveAccessibleName(limit.question);
  expect(card().getByLabelText("Your own answer")).toHaveValue("Keep this draft");
});

it("offers to load the list again after a failure", async () => {
  const { app, serve, questions, ready } = renderQuestions();
  await ready();
  questions.mockRejectedValueOnce(refusal(503, "unavailable"));
  app.state.reload();
  await ready();
  // The deck that was read before stays usable.
  expect(front()).toHaveAccessibleName(limit.question);
  expect(card().getByRole("button", { name: /Slow down/ })).not.toHaveAttribute("aria-disabled");
  fireEvent.click(screen.getByRole("button", { name: "Retry" }));
  await ready();
  expect(screen.queryByRole("alert")).toBeNull();
  await serve(listOf([]));
  expect(screen.getByText("All decided")).toBeVisible();
});

it("tells the room that is left only near the limit, by the size V1 stores", () => {
  expect(answerRoom("a".repeat(1000))).toBeUndefined();
  expect(answerRoom("a".repeat(4096))).toBe(0);
  expect(answerRoom("ø".repeat(2000))).toBe(48);
  expect(answerRoom("ø".repeat(2049))).toBeLessThan(0);
});

it("shows the failed answer and its reason when the room closed", async () => {
  const question = closedOf(limit, { state: "room_closed", last_action: {
    kind: "answer", number: limit.number, conversation_id: limit.conversation_id, action_id: "a1",
    state: "failed", can_undo: false, reason_code: "room_closed", reason: "The sandbox was deleted.", text: "My alternative",
  } });
  const { ready } = renderQuestions({ open: [], closed: [question] });
  await ready();
  fireEvent.click(screen.getByRole("button", { name: "Answered" }));
  const row = closed(limit.question);
  expect(row.getByText(/Your answer was not sent/)).toHaveTextContent("The sandbox was deleted.");
  expect(row.getByText("My alternative")).toHaveClass("question-comment");
});

it.each([
  { state: "withdrawn", choice: 2, text: undefined },
  { state: "withdrawn", choice: undefined, text: "A note" },
  { state: "room_closed", choice: 2, text: "A note" },
])("shows a failed $state answer with choice $choice and text $text", async ({ state, choice, text }) => {
  const question = closedOf(limit, { state, last_action: {
    kind: "answer", number: limit.number, conversation_id: limit.conversation_id, action_id: "a1",
    state: "failed", can_undo: false, reason: "No longer needed.", choice, choice_label: choice ? "Slow down" : undefined, text,
  } });
  const { ready } = renderQuestions({ open: [], closed: [question] });
  await ready();
  fireEvent.click(screen.getByRole("button", { name: "Answered" }));
  const row = closed(limit.question);
  expect(row.getByText(/Your answer was not sent/)).toHaveTextContent("No longer needed.");
  if (choice) expect(row.getByText("2. Slow down")).toBeVisible();
  if (text) expect(row.getByText(text)).toBeVisible();
});

it.each(["withdrawn", "room_closed"])("shows a %s decision without inventing a merge card or claiming an unknown outcome failed", async state => {
  const question = "!12 Retry a declined card";
  const last_action = { ...pendingMerge().action, state: "failed" as const, can_undo: false,
    reason_code: "outcome_unconfirmed", reason: "GitLab access was lost.", text: "Check the pipeline" };
  const { ready } = renderQuestions({ open: [], closed: [closedOf(limit, { number: 20, question, state, last_action })] });
  await ready();
  fireEvent.click(screen.getByRole("button", { name: "Answered" }));
  expect(closed(question).getByText("Merge: outcome unknown. GitLab access was lost.")).toBeVisible();
  expect(closed(question).getByText("Check the pipeline")).toBeVisible();
  expect(closed(question).queryByText(/not carried out|not sent|closed by the agent/i)).toBeNull();
});

it("names a closed Return and falls back to the closing reason", async () => {
  const question = "!12 Update invoices";
  const last_action = { ...pendingMerge().action, action: "return" as const, state: "failed" as const, can_undo: false, text: "Review this" };
  const { ready } = renderQuestions({ open: [], closed: [closedOf(limit, {
    number: 20, question, state: "withdrawn", close_reason: "The request was closed.", last_action,
  })] });
  await ready();
  fireEvent.click(screen.getByRole("button", { name: "Answered" }));
  expect(closed(question).getByText("Return: not carried out. The request was closed.")).toBeVisible();
  expect(closed(question).getByText("Review this")).toBeVisible();
});

it("opens and focuses a linked answer when the list arrives with another question still open", async () => {
  const { ready } = renderQuestions({ open: [drafts], closed: [closedOf(limit, { state: "answered" })], wanted: limit.number });
  await ready();
  expect(screen.getByRole("article", { name: limit.question })).toHaveFocus();
  fireEvent.click(screen.getByRole("button", { name: "Open questions" }));
  expect(front()).toHaveAccessibleName(drafts.question);
});

it("prefers the open card when its number is also in Answered", async () => {
  const { ready } = renderQuestions({ open: [drafts, limit], closed: [closedOf(limit, { state: "answered" })], wanted: limit.number });
  await ready();
  expect(front()).toHaveAccessibleName(limit.question);
});
