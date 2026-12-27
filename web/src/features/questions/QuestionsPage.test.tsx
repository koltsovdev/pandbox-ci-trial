// @vitest-environment jsdom
import "@testing-library/jest-dom/vitest";
import { act, cleanup, fireEvent, screen, within } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import type { QuestionList } from "../../api";
import { answerRoom } from "./answers";
import { card, closedOf, drafts, front, limit, listOf, refusal, renderQuestions, session } from "./questions.test.fixtures";

afterEach(() => {
  cleanup();
  vi.useRealTimers();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

const closed = (name: string) => within(screen.getByRole("article", { name }));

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

it("takes an answer without lists for an empty one", async () => {
  const { ready, serve } = renderQuestions();
  await ready();
  await serve({} as QuestionList);
  expect(screen.getByText("All decided")).toBeVisible();
});

it("offers to load the list again after a failure", async () => {
  const { app, serve, questions, ready } = renderQuestions();
  await ready();
  questions.mockRejectedValueOnce(refusal(503, "unavailable"));
  app.state.reload();
  await ready();
  // The deck that was read before stays usable.
  expect(front()).toHaveAccessibleName(limit.question);
  expect(card().getByRole("button", { name: /Slow down/ })).toBeEnabled();
  fireEvent.click(screen.getByRole("button", { name: "Retry" }));
  await ready();
  expect(screen.queryByRole("alert")).toBeNull();
  await serve(listOf([]));
  expect(screen.getByText("All decided")).toBeVisible();
});

it("tells the room that is left only near the limit, by the size V1 stores", () => {
  expect(answerRoom("a".repeat(1000))).toBeUndefined();
  expect(answerRoom("a".repeat(4096))).toBe(0);
  expect(answerRoom("я".repeat(2000))).toBe(48);
  expect(answerRoom("я".repeat(2049))).toBeLessThan(0);
});
