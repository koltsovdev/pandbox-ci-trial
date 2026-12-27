// @vitest-environment jsdom
import { act, cleanup } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { api } from "../../api";
import { keyOf } from "./questionsContext";
import { drafts, later, limit, listOf, refusal, renderQuestions, wait } from "./questions.test.fixtures";

afterEach(() => {
  cleanup();
  vi.useRealTimers();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

async function open() {
  const page = renderQuestions();
  await page.ready();
  const { app } = page;
  return { ...page, state: () => app.state, take: (question = limit, choice = 2, text = "") => act(() => app.state.answer(question, { choice, text })) };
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
  await serve(listOf([drafts, later], [{ ...limit, state: "withdrawn", close_reason: "Moot" }]));
  expect(state().held).toBeUndefined();
  expect(state().missed).toEqual([limit]);
  await wait(10_000);
  expect(answer).not.toHaveBeenCalled();
});

it("does not call an answer missed when another tab gave the same one", async () => {
  const { answer, take, state, serve } = await open();
  take();
  await serve(listOf([drafts, later], [{ ...limit, state: "answered", choice: 2, choice_label: "Slow down" }]));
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
  await serve(listOf([drafts, later], [{ ...limit, state: "answered", choice: 2, choice_label: "Slow down" }]));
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
  expect(state().errors.get(keyOf(limit))).toBe("Pandbox could not confirm the answer. Send the same answer again to check.");
});

it("brings a refused answer back and repeats the same answer with the same key", async () => {
  const { answer, take, state } = await open();
  answer.mockRejectedValue(refusal(503, "conversation_unconfirmed"));
  take(limit, 2, "Carefully");
  await wait(5000);
  expect(state().away.size).toBe(0);
  expect(state().errors.get(keyOf(limit))).toMatch(/could not confirm/);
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
