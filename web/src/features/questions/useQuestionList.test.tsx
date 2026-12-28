// @vitest-environment jsdom
import { act, cleanup } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { api } from "../../api";
import type { OpenCard } from "./mergeDecision";
import { keyOf } from "./questionsContext";
import { closedOf, drafts, front, later, limit, listOf, ready as merge, refusal, renderQuestions, session, wait } from "./questions.test.fixtures";

afterEach(() => {
  cleanup();
  vi.useRealTimers();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

async function open(cards?: Parameters<typeof renderQuestions>[0]) {
  const page = renderQuestions(cards);
  await page.ready();
  const { app } = page;
  return { ...page, state: () => app.state, take: (question: OpenCard = limit, choice = 2, text = "") => act(() => app.state.answer(question, { choice, text })) };
}

function hide() {
  vi.spyOn(document, "visibilityState", "get").mockReturnValue("hidden");
  act(() => { document.dispatchEvent(new Event("visibilitychange")); });
}

it("sends an answer once its five seconds are over", async () => {
  const { answer, state, take, questions } = await open();
  take(limit, 2, " Carefully \n");
  await wait(4999);
  expect(answer).not.toHaveBeenCalled();
  expect(state().away.has(keyOf(limit))).toBe(true);
  questions.mockResolvedValue(listOf([drafts, later]));
  await wait(1);
  expect(answer.mock.calls).toEqual([["c1", 17, { choice: 2, text: "Carefully" }, expect.any(String)]]);
  expect(state().list?.open).toEqual([drafts, later]);
  expect(state().away.size).toBe(0);
  expect(state().drafts.get(keyOf(limit)).text).toBe("");
});

it("forgets an answer that was taken back and keeps its text", async () => {
  const { answer, state, take } = await open();
  take(limit, 2, "Carefully");
  act(() => { expect(state().undo()).toBe(limit); });
  await wait(10_000);
  expect(answer).not.toHaveBeenCalled();
  expect(state().away.size).toBe(0);
  expect(state().drafts.get(keyOf(limit))).toEqual({ choice: 0, text: "Carefully" });
});

it("sends the waiting answer with the next one", async () => {
  const { answer, take, state } = await open();
  take(limit);
  take(drafts, 1);
  expect(answer.mock.calls.map(call => call[1])).toEqual([17]);
  expect(state().held?.question).toBe(drafts);
});

it("sends the waiting answer when the page is hidden, and only once", async () => {
  const { answer, take } = await open();
  take();
  hide();
  expect(answer).toHaveBeenCalledTimes(1);
  act(() => { window.dispatchEvent(new Event("pagehide")); });
  await wait(10_000);
  expect(answer).toHaveBeenCalledTimes(1);
});

it("sends the waiting answer when the browser closes the page without hiding it", async () => {
  const { answer, take } = await open();
  take();
  act(() => { window.dispatchEvent(new Event("pagehide")); });
  expect(answer).toHaveBeenCalledTimes(1);
});

it("asks the browser to finish the request of a closed tab", async () => {
  const fetch = vi.fn<(path: string, init: RequestInit) => Promise<Response>>(async () => new Response("{}", { status: 202 }));
  vi.stubGlobal("fetch", fetch);
  await api.answerQuestion("c1", 17, { choice: 1, text: "" }, "key").catch(() => {});
  expect(fetch.mock.calls[0][1]).toMatchObject({ method: "POST", keepalive: true });
});

it("does not send an answer to a question that closed meanwhile", async () => {
  const { answer, take, state, serve } = await open();
  take();
  await serve(listOf([drafts, later], [closedOf(limit, { state: "withdrawn", close_reason: "Moot" })]));
  expect(state().held).toBeUndefined();
  expect(state().missed).toEqual([limit]);
  await wait(10_000);
  expect(answer).not.toHaveBeenCalled();
});

it("does not call an answer missed when another tab gave the same one", async () => {
  const { answer, take, state, serve } = await open();
  take();
  await serve(listOf([drafts, later], [closedOf(limit, { state: "answered", choice: 2, choice_label: "Slow down" })]));
  expect(state().held).toBeUndefined();
  expect(state().missed).toEqual([]);
  await wait(10_000);
  expect(answer).not.toHaveBeenCalled();
});

it("does not call an answer missed while it is on its way", async () => {
  const { answer, take, state, serve } = await open();
  let accept = (_: { message: { id: string; state: string } }) => {};
  answer.mockReturnValue(new Promise(resolve => { accept = resolve; }));
  take();
  hide();
  await serve(listOf([drafts, later], [closedOf(limit, { state: "answered", choice: 2, choice_label: "Slow down" })]));
  expect(state().away.has(keyOf(limit))).toBe(true);
  await act(async () => accept({ message: { id: "m", state: "accepted" } }));
  await wait();
  expect(state().missed).toEqual([]);
  expect(state().away.size).toBe(0);
});

it("does not claim that an answer was not sent when the connection broke", async () => {
  const { answer, take, state } = await open();
  answer.mockRejectedValue(new TypeError("Failed to fetch"));
  take();
  await wait(5000);
  expect(state().errors.get(keyOf(limit))?.message).toBe("Pandbox could not confirm the answer. Send the same answer again to check.");
});

it("brings a refused answer back and repeats the same answer with the same key", async () => {
  const { answer, take, state } = await open();
  answer.mockRejectedValue(refusal(503, "conversation_unconfirmed"));
  take(limit, 2, "Carefully");
  await wait(5000);
  expect(state().away.size).toBe(0);
  expect(state().errors.get(keyOf(limit))?.message).toMatch(/could not confirm/);
  expect(state().drafts.get(keyOf(limit))).toEqual({ choice: 2, text: "Carefully" });
  take(limit, 2, " Carefully ");
  // It may have arrived the first time, so it is not held for Undo.
  expect(answer).toHaveBeenCalledTimes(2);
  expect(state().held).toBeUndefined();
  expect(state().errors.size).toBe(0);
  await wait();
  take(limit, 2, "Quickly");
  expect(state().held).toBeDefined();
  await wait(5000);
  const keys = answer.mock.calls.map(call => call[3]);
  expect(keys[1]).toBe(keys[0]);
  expect(keys[2]).not.toBe(keys[0]);
});

const next = { ...merge, merge: { ...merge.merge, sha: "next" } };
const mergeKey = keyOf(merge);

it("sends the decision about a merge request with the commit the user saw", async () => {
  const { decide, answer, state, take, questions, serve } = await open({ open: [merge] });
  take(merge, 3, " Thanks ");
  // Its new commit arrives while the decision is held.
  await serve(listOf([next]));
  await wait(4999);
  expect(decide).not.toHaveBeenCalled();
  questions.mockResolvedValue(listOf([]));
  await wait(1);
  expect(decide.mock.calls).toEqual([["c1", 20, { action: "merge_delete_branch", sha: "head", text: "Thanks" }, expect.any(String)]]);
  expect(answer).not.toHaveBeenCalled();
  expect(state().list?.open).toEqual([]);
});

it("holds the next decision after a refusal, and repeats an unconfirmed one at once", async () => {
  const { decide, state, take } = await open({ open: [merge] });
  decide.mockRejectedValue(refusal(409, "merge_refused", "GitLab did not merge it: not approved"));
  take(merge, 2);
  await wait(5000);
  expect(state().errors.get(mergeKey)?.message).toBe("GitLab did not merge it: not approved.");
  decide.mockRejectedValue(new TypeError("Failed to fetch"));
  take(merge, 2);
  expect(state().held).toBeDefined();
  await wait(5000);
  expect(state().errors.get(mergeKey)?.message).toMatch(/could not confirm/);
  take(merge, 2);
  expect(state().held).toBeUndefined();
  expect(decide).toHaveBeenCalledTimes(3);
  const keys = decide.mock.calls.map(call => call[3]);
  expect(keys[1]).not.toBe(keys[0]);
  expect(keys[2]).toBe(keys[1]);
});

it("keeps a comment while a new commit is checked", async () => {
  const { decide, state, take, serve } = await open({ open: [merge] });
  take(merge, 2, "Mind the letter");
  await serve(listOf([]));
  expect(state().held).toBeUndefined();
  expect(state().missed).toEqual([merge]);
  await serve(listOf([next]));
  // The new commit was not seen yet, so only the comment is left.
  expect(state().missed).toEqual([]);
  expect(state().drafts.get(mergeKey)).toEqual({ choice: 0, text: "Mind the letter" });
  await wait(10_000);
  expect(decide).not.toHaveBeenCalled();
});

it("does not say that an unconfirmed decision was missed", async () => {
  const { decide, state, take, serve } = await open({ open: [merge] });
  decide.mockRejectedValue(new TypeError("Failed to fetch"));
  take(merge, 0, "Rename it");
  await wait(5000);
  await serve(listOf([]));
  expect(state().missed).toEqual([]);
  await serve(listOf([next]));
  expect(state().errors.size).toBe(0);
  expect(state().drafts.get(mergeKey).text).toBe("Rename it");
});

it("puts the merge requests among the questions by time", async () => {
  const early = { ...merge, asked_at: "2026-12-25T09:00:00Z" };
  const { state, questions, serve } = await open({ open: [limit, later, early] });
  expect(state().list?.open).toEqual([early, limit, later]);
  // An older V1 does not name them.
  await serve({ open: [limit], closed: [] });
  expect(state().list?.open).toEqual([limit]);
  expect(questions).toHaveBeenCalledTimes(2);
});

it("reads the list again when the questions of a sandbox change and when the window gets the focus", async () => {
  const { app, questions, state } = await open();
  expect(questions).toHaveBeenCalledTimes(1);
  const show = async (open_questions: number[]) => { act(() => app.showSessions([{ ...session, open_questions }])); await wait(); };
  await show([17, 18, 19]);
  expect(questions).toHaveBeenCalledTimes(2);
  // Another change of the sandbox is not one of the list.
  await show([17, 18, 19]);
  expect(questions).toHaveBeenCalledTimes(2);
  act(() => state().drafts.set(keyOf(limit), { choice: 0, text: "Carefully" }));
  questions.mockResolvedValue(listOf([drafts, later], [closedOf(limit, { state: "withdrawn" })]));
  await show([18, 19]);
  expect(questions).toHaveBeenCalledTimes(3);
  expect(state().list?.open).toEqual([drafts, later]);
  expect(state().missed).toEqual([limit]);
  expect(front().textContent).toContain("Carefully");
  act(() => { window.dispatchEvent(new Event("focus")); });
  await wait();
  expect(questions).toHaveBeenCalledTimes(4);
  expect(state().missed).toEqual([limit]);
});

it.each([[409, "conversation_not_active", false], [429, "inbox_full", false], [500, "internal", true]])("tells a refusal from an unknown outcome: %s %s", async (status, code, unconfirmed) => {
  const { answer, take, state } = await open();
  answer.mockRejectedValue(refusal(status, code));
  take();
  await wait(5000);
  expect(state().errors.get(keyOf(limit))).toEqual({ message: unconfirmed ? expect.stringMatching(/could not confirm/) : expect.not.stringMatching(/could not confirm/), unconfirmed });
});
