// @vitest-environment jsdom
import { act, cleanup } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { api, type QuestionActionResponse, type QuestionList } from "../../api";
import type { OpenCard } from "./mergeDecision";
import { keyOf } from "./questionsContext";
import { closedOf, drafts, front, later, limit, listOf, pendingMerge, pendingOf, serverTime, ready as merge, refusal, renderQuestions, session, wait } from "./questions.test.fixtures";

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

function deferred<T>() {
  let resolve!: (value: T) => void;
  const promise = new Promise<T>(done => { resolve = done; });
  return { promise, resolve };
}

const pending = pendingOf(limit);
const accepted = { action: pending.action, server_time: serverTime };
const cancelled: QuestionActionResponse = {
  action: { kind: "answer", conversation_id: "c1", number: 17, state: "cancelled", can_undo: false }, server_time: serverTime,
};

it("finishes a read under frequent signals and queues just one more", async () => {
  const { questions, app, state } = await open();
  const read = deferred<QuestionList>();
  const queued = deferred<QuestionList>();
  questions.mockReturnValueOnce(read.promise).mockReturnValueOnce(queued.promise);
  const versions = { s2: 1 };
  act(() => app.signal({ snapshotGeneration: 1, conversationListVersions: versions }));
  const signal = questions.mock.calls[1][0]!;
  act(() => app.signal({ snapshotGeneration: 2, conversationListVersions: versions }));
  for (let n = 2; n < 10; n++) {
    act(() => app.signal({ snapshotGeneration: 2, conversationListVersions: { s2: n } }));
    act(() => { window.dispatchEvent(new Event("focus")); });
  }
  expect(signal.aborted).toBe(false);
  expect(questions).toHaveBeenCalledTimes(2);
  await act(async () => read.resolve(listOf([drafts])));
  expect(state().list?.open).toEqual([drafts]);
  expect(questions).toHaveBeenCalledTimes(3);
  await act(async () => queued.resolve(listOf([later])));
  expect(state().list?.open).toEqual([later]);
  expect(questions).toHaveBeenCalledTimes(3);
  const latest = { s2: 10 };
  act(() => app.signal({ snapshotGeneration: 2, conversationListVersions: latest }));
  await wait();
  expect(questions).toHaveBeenCalledTimes(4);
  act(() => app.signal({ snapshotGeneration: 3, conversationListVersions: latest }));
  await wait();
  expect(questions).toHaveBeenCalledTimes(5);
});

it("sends immediately and uses the server's remaining time even with a different local clock", async () => {
  const { answer, state, take, questions } = await open();
  answer.mockResolvedValueOnce({ ...accepted, server_time: "2026-12-25T11:00:03.000Z" });
  take(limit, 2, " Carefully \n");
  expect(answer.mock.calls).toEqual([["c1", 17, { choice: 2, text: "Carefully" }, expect.any(String)]]);
  await wait();
  expect(state().list?.pending[0].action).toEqual(pending.action);
  expect(state().away.has(keyOf(limit))).toBe(true);
  questions.mockResolvedValue(listOf([drafts, later], [closedOf(limit, { state: "answered", choice: 2, answer: "Carefully" })]));
  await wait(1999);
  expect(state().held).toBeDefined();
  await wait(1);
  expect(state().held).toBeUndefined();
  expect(state().away.size).toBe(0);
  expect(state().drafts.get(keyOf(limit)).text).toBe("");
  expect(answer).toHaveBeenCalledOnce();
});

it("cancels by key before acceptance, waits for confirmation and ignores a late 202", async () => {
  const { answer, undo, take, state } = await open();
  const post = deferred<QuestionActionResponse>();
  const cancel = deferred<QuestionActionResponse>();
  answer.mockReturnValueOnce(post.promise);
  undo.mockReturnValueOnce(cancel.promise);
  take(limit, 2, "Carefully");
  const key = answer.mock.calls[0][3];
  act(() => { void state().undo(); void state().undo(); });
  expect(undo.mock.calls).toEqual([["c1", 17, key]]);
  expect(state().held?.undoing).toBe(true);
  expect(state().away.has(keyOf(limit))).toBe(true);
  await act(async () => cancel.resolve(cancelled));
  expect(state().drafts.get(keyOf(limit))).toEqual({ choice: 0, text: "Carefully" });
  expect(state().away.size).toBe(0);
  await act(async () => post.resolve(accepted));
  expect(state().held).toBeUndefined();
  expect(state().list?.pending).toEqual([]);
  take(limit, 2, "Carefully");
  expect(answer.mock.calls[1][3]).not.toBe(key);
  await wait();
});

it("keeps a new answer when the first POST confirmed cancellation before Undo replied", async () => {
  const { answer, undo, take, state } = await open();
  const post = deferred<QuestionActionResponse>();
  const cancel = deferred<QuestionActionResponse>();
  answer.mockReturnValueOnce(post.promise);
  undo.mockReturnValueOnce(cancel.promise);
  take();
  act(() => { void state().undo(); });
  await act(async () => post.resolve(cancelled));
  expect(state().away.size).toBe(0);
  take(limit, 1, "New answer");
  await wait();
  await act(async () => cancel.resolve(cancelled));
  expect(state().held?.answer).toEqual({ choice: 1, text: "New answer" });
  expect(state().list?.pending[0].action.action_id).toBe(answer.mock.calls[1][3]);
});

it("does not restart the countdown when the list arrived before the 202", async () => {
  const { answer, take, state, serve } = await open();
  const post = deferred<QuestionActionResponse>();
  answer.mockReturnValueOnce(post.promise);
  take();
  await serve({ ...listOf([]), pending: [pending], server_time: "2026-12-25T11:00:04.000Z" });
  const until = state().list?.pending[0].until;
  await act(async () => post.resolve(accepted));
  expect(state().held?.until).toBe(until);
  expect(state().list?.pending[0].until).toBe(until);
});

it("does not let an old read undo an answer or its cancellation", async () => {
  const { take, state, questions, answer, undo } = await open();
  undo.mockResolvedValueOnce({ ...cancelled, action: { ...cancelled.action, action_id: pending.action.action_id } });
  const beforeAnswer = deferred<QuestionList>();
  const afterAnswer = deferred<QuestionList>();
  const beforeUndo = deferred<QuestionList>();
  questions.mockReturnValueOnce(beforeAnswer.promise).mockReturnValueOnce(afterAnswer.promise);
  state().reload();
  answer.mockResolvedValueOnce(accepted);
  take();
  await wait();
  await act(async () => beforeAnswer.resolve(listOf([limit])));
  expect(state().list?.open).toEqual([drafts, later]);
  expect(state().list?.pending).toHaveLength(1);
  await act(async () => afterAnswer.resolve({ ...listOf([drafts]), pending: [pending] }));
  expect(state().list?.open).toEqual([drafts]);
  questions.mockReturnValueOnce(beforeUndo.promise);
  state().reload();
  await act(async () => { await state().undo(); });
  const afterUndo = deferred<QuestionList>();
  questions.mockReturnValueOnce(afterUndo.promise);
  await act(async () => beforeUndo.resolve({ ...listOf([]), pending: [pending] }));
  expect(state().away.size).toBe(0);
  expect(state().list?.open).toEqual([limit, drafts].map(q => expect.objectContaining(q)));
  await act(async () => afterUndo.resolve(listOf([limit, drafts, later])));
});

it("keeps the local draft through another device's pending answer and cancellation", async () => {
  const { state, serve } = await open();
  const id = keyOf(limit);
  act(() => state().drafts.set(id, { choice: 0, text: "Local" }));
  await serve({ ...listOf([drafts]), pending: [pending] });
  expect(state().missed).toEqual([]);
  expect(state().held?.remote).toBe(true);
  expect(state().list?.pending[0].action.action_id).toBe("other");
  const restored = { ...limit, last_action: { ...cancelled.action, action_id: "other", text: "Remote" } };
  await serve(listOf([restored]));
  expect(state().drafts.get(id).text).toBe("Local");
  act(() => state().drafts.clear(id));
  await serve(listOf([restored]));
  expect(state().drafts.get(id).text).toBe("");
  await serve(listOf([{ ...restored, last_action: { ...restored.last_action, action_id: "another" } }]));
  expect(state().drafts.get(id)).toEqual({ choice: 0, text: "Remote" });
});

it("only marks a pending question missed when it actually closes", async () => {
  const { state, serve } = await open();
  act(() => state().drafts.set(keyOf(limit), { choice: 0, text: "Local" }));
  await serve({ ...listOf([]), pending: [pending] });
  expect(state().missed).toHaveLength(0);
  await serve(listOf([], [closedOf(limit, { state: "withdrawn" })]));
  expect(state().missed.map(keyOf)).toEqual([keyOf(limit)]);
});

it("keeps both pending answers when the tab hides or closes", async () => {
  const { answer, take, state, view } = await open();
  // Equal deadlines are ordered by action ID, independently of the local Undo order.
  answer.mockResolvedValueOnce({ action: pendingOf(limit, "b").action, server_time: serverTime })
    .mockResolvedValueOnce({ action: pendingOf(drafts, "a").action, server_time: serverTime });
  take();
  take(drafts, 1);
  expect(answer.mock.calls.map(call => call[1])).toEqual([17, 18]);
  hide();
  act(() => { window.dispatchEvent(new Event("pagehide")); });
  await wait();
  expect(state().list?.pending.map(q => q.number)).toEqual([18, 17]);
  expect(state().held?.question).toBe(drafts);
  view.unmount();
  expect(answer).toHaveBeenCalledTimes(2);
});

it("requests server Undo with keepalive and sends both kinds of cancellation without a body", async () => {
  const fetch = vi.fn<(path: string, init: RequestInit) => Promise<Response>>(async () => new Response("{}"));
  vi.stubGlobal("fetch", fetch);
  await api.answerQuestion("c1", 17, { choice: 1, text: "" }, "key");
  await api.undoQuestion("c1", 17, "key");
  await api.undoQuestionAction("c1", "a/b");
  const decision = { action: "merge" as const, sha: "head", target_branch: "main", text: "" };
  await api.decideMergeRequest("c1", 20, decision, "decision-key");
  await api.undoMergeDecision("c1", 20, "decision-key");
  const [post, byKey, byId, mergePost, mergeUndo] = fetch.mock.calls;
  expect(mergePost[0]).toBe("/v1/conversations/c1/merge-requests/20/decision");
  expect(mergePost[1]).toMatchObject({ method: "POST", keepalive: true });
  expect(JSON.parse(String(mergePost[1].body))).toEqual({ ...decision, undo: true });
  expect(mergeUndo[0]).toBe("/v1/conversations/c1/merge-requests/20/undo");
  for (const request of [mergePost, mergeUndo]) expect(new Headers(request[1].headers).get("Idempotency-Key")).toBe("decision-key");
  expect(post[1]).toMatchObject({ method: "POST", keepalive: true });
  expect(JSON.parse(String(post[1].body))).toEqual({ choice: 1, text: "", undo: true });
  expect(new Headers(post[1].headers).get("Idempotency-Key")).toBe("key");
  expect(byKey[0]).toBe("/v1/conversations/c1/questions/17/undo");
  expect(new Headers(byKey[1].headers).get("Idempotency-Key")).toBe("key");
  expect(byId[0]).toBe("/v1/conversations/c1/question-actions/a%2Fb/undo");
  for (const [, init] of [byKey, byId, mergeUndo]) {
    expect(init.method).toBe("POST");
    expect(init.body).toBeUndefined();
  }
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
  expect(answer).toHaveBeenCalledOnce();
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

it("sends the decision immediately with the commit and branch on screen and never resends on pagehide", async () => {
  const { decide, answer, take } = await open({ open: [merge] });
  take(merge, 3, " Thanks ");
  expect(decide.mock.calls).toEqual([["c1", 20, {
    action: "merge_delete_branch", sha: "head", target_branch: "main", text: "Thanks",
  }, expect.any(String)]]);
  hide();
  act(() => { window.dispatchEvent(new Event("pagehide")); });
  await wait();
  expect(decide).toHaveBeenCalledOnce();
  expect(answer).not.toHaveBeenCalled();
});

it("cancels an in-flight decision by key before its acknowledgement and ignores a late POST", async () => {
  const { decide, undoMerge, state, take } = await open({ open: [merge] });
  const post = deferred<QuestionActionResponse>();
  decide.mockReturnValueOnce(post.promise);
  take(merge, 0, "Please revise");
  const key = decide.mock.calls[0][3];
  undoMerge.mockResolvedValueOnce({ action: { ...cancelled.action, number: 20, kind: "merge_decision" }, server_time: serverTime });
  await act(async () => { await state().undo(); });
  expect(undoMerge).toHaveBeenCalledWith("c1", 20, key);
  await act(async () => post.resolve({ action: pendingMerge().action, server_time: serverTime }));
  expect(state().held).toBeUndefined();
  expect(state().drafts.get(mergeKey)).toEqual({ choice: 0, text: "Please revise" });
  take(merge, 0, "Please revise");
  expect(decide.mock.calls[1][3]).not.toBe(key);
  await wait();
});

it("uses a new key after a refusal and the same one to check a lost reply", async () => {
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

it.each([0, 1, 2, 3])("clears the submitted draft when acknowledged decision %i leaves the list", async choice => {
  const { state, take, serve } = await open({ open: [merge] });
  take(merge, choice, " Thanks ");
  await wait();
  await serve(listOf([]));
  expect(state().drafts.get(mergeKey)).toEqual({ choice: 0, text: "" });
  expect(state().missed).toEqual([]);
});

it("keeps a new draft when the submitted decision leaves the list", async () => {
  const { state, take, serve } = await open({ open: [merge] });
  take(merge, 0, "Original");
  await wait();
  act(() => state().drafts.set(mergeKey, { choice: 0, text: "New comment" }));
  await serve(listOf([]));
  expect(state().drafts.get(mergeKey).text).toBe("New comment");
});

it.each(["device_revoked", "outcome_unconfirmed"])("keeps the comment when a closed decision reports %s", async reason_code => {
  const { state, take, serve, decide } = await open({ open: [merge] });
  take(merge, 2, "My review");
  await wait();
  const last_action = { ...pendingMerge().action, action_id: decide.mock.calls[0][3], text: "My review",
    state: "failed" as const, can_undo: false, reason_code };
  await serve(listOf([], [closedOf(limit, { number: merge.number, state: "withdrawn", last_action })]));
  expect(state().drafts.get(mergeKey).text).toBe("My review");
  expect(state().missed).toEqual([]);
});

it("keeps a comment while a new commit is checked", async () => {
  const { decide, state, take, serve } = await open({ open: [merge] });
  take(merge, 2, "Mind the letter");
  await serve(listOf([]));
  expect(state().held).toBeUndefined();
  expect(state().missed).toEqual([]);
  // After checks the server returns the failed action on the new head.
  const last_action = { ...pendingMerge().action, action_id: decide.mock.calls[0][3], text: "Mind the letter",
    state: "failed" as const, can_undo: false, reason_code: "merge_request_changed" };
  await serve(listOf([{ ...next, last_action }]));
  expect(state().missed).toEqual([]);
  expect(state().drafts.get(mergeKey)).toEqual({ choice: 0, text: "Mind the letter" });
  await wait(10_000);
  expect(decide).toHaveBeenCalledOnce();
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

it("adopts the other device's pending action on conflict without offering local Undo", async () => {
  const { answer, undo, take, state } = await open();
  const error = refusal(409, "decision_in_progress");
  Object.assign(error.body, accepted);
  answer.mockRejectedValueOnce(error);
  take(limit, 2, "My draft");
  await wait();
  expect(state().list?.pending[0].action).toEqual(pending.action);
  expect(state().held?.remote).toBe(true);
  expect(state().drafts.get(keyOf(limit)).text).toBe("My draft");
  expect(state().missed).toEqual([]);
  expect(undo).not.toHaveBeenCalled();
});

it("retries an unconfirmed cancellation with the original answer key", async () => {
  const { answer, questions, undo, take, state } = await open();
  answer.mockResolvedValueOnce(accepted);
  take();
  await wait();
  questions.mockResolvedValue({ ...listOf([drafts, later]), pending: [pending] });
  undo.mockRejectedValueOnce(refusal(503, "conversation_unconfirmed"));
  await act(async () => { await state().undo(); });
  expect(state().held?.undoing).toBe(false);
  expect(state().undoProblem).toMatch(/Try again/);
  expect(state().away.has(keyOf(limit))).toBe(true);
  questions.mockResolvedValue(listOf([limit, drafts, later]));
  undo.mockResolvedValueOnce({ ...cancelled, action: { ...cancelled.action, action_id: pending.action.action_id } });
  await act(async () => { await state().undo(); });
  const request = ["c1", limit.number, answer.mock.calls[0][3]];
  expect(undo.mock.calls).toEqual([request, request]);
  expect(state().held).toBeUndefined();
  expect(state().undoProblem).toBeUndefined();
});

it("clears an unconfirmed cancellation when the next list confirms it", async () => {
  const { answer, questions, undo, take, state } = await open();
  answer.mockResolvedValueOnce(accepted);
  take();
  await wait();
  questions.mockResolvedValue(listOf([{ ...limit, last_action: { ...cancelled.action, action_id: pending.action.action_id } }]));
  undo.mockRejectedValueOnce(refusal(503, "conversation_unconfirmed"));
  await act(async () => { await state().undo(); });
  expect(state().held).toBeUndefined();
  expect(state().undoProblem).toBeUndefined();
  expect(state().away.size).toBe(0);
});

it.each(["cancelled", "failed", "executed"] as const)("replays an uncertain answer whose action is now %s", async outcome => {
  const { answer, take, state, questions } = await open();
  answer.mockRejectedValueOnce(refusal(503, "conversation_unconfirmed"));
  take(limit, 2, "Carefully");
  await wait();
  const action = { ...pending.action, state: outcome, can_undo: false, text: "Carefully", choice: 2,
    reason: outcome === "failed" ? "Inbox full" : undefined };
  answer.mockResolvedValueOnce({ action, server_time: serverTime });
  questions.mockResolvedValue(outcome === "executed"
    ? listOf([], [closedOf(limit, { state: "answered", choice: 2, answer: "Carefully", last_action: action })])
    : listOf([{ ...limit, last_action: action }]));
  take(limit, 2, "Carefully");
  await wait();
  expect(answer.mock.calls[1][3]).toEqual(answer.mock.calls[0][3]);
  expect(state().held).toBeUndefined();
  expect(state().list?.open).toHaveLength(outcome === "executed" ? 0 : 1);
  expect(state().drafts.get(keyOf(limit))).toEqual({ choice: 0, text: outcome === "executed" ? "" : "Carefully" });
  expect(state().errors.get(keyOf(limit))?.message).toBe(action.reason);
});

it("does not revive a pending action when another device cancelled it before the 202 arrived", async () => {
  const { answer, take, state, serve } = await open();
  const post = deferred<QuestionActionResponse>();
  answer.mockReturnValueOnce(post.promise);
  take();
  await serve({ ...listOf([]), pending: [pending] });
  await serve(listOf([{ ...limit, last_action: { ...pending.action, state: "cancelled", can_undo: false } }]));
  await act(async () => post.resolve(accepted));
  expect(state().held).toBeUndefined();
  expect(state().away.size).toBe(0);
  expect(state().list?.pending).toHaveLength(0);
});

it("returns a failed action from another device with its reason and text but no selection", async () => {
  const { state, serve } = await open();
  await serve({ ...listOf([]), pending: [pending] });
  const last_action = { ...pending.action, state: "failed" as const, can_undo: false, choice: 2, text: "Carefully", reason: "Inbox full" };
  await serve(listOf([{ ...limit, last_action }]));
  expect(state().errors.get(keyOf(limit))?.message).toBe("Inbox full");
  expect(state().drafts.get(keyOf(limit))).toEqual({ choice: 0, text: "Carefully" });
  expect(state().missed).toHaveLength(0);
});

it("keeps the context stable for unrelated workspace messages", async () => {
  const { app, state } = await open();
  const value = state();
  act(() => app.showSessions([{ ...session, status: "running" }]));
  expect(state()).toBe(value);
});

it.each(["before", "after"])("cancels a matching pending answer read %s losing the POST response without resubmitting", async when => {
  const { take, state, answer, undo, serve, questions } = await open();
  let fail!: () => void;
  answer.mockReturnValueOnce(new Promise((_, reject) => { fail = () => reject(new TypeError("Disconnected")); }));
  take(limit, 2, " Carefully ");
  const matching = { ...pending, action: { ...pending.action, choice: 2, text: "Carefully" } };
  const snapshot = { ...listOf([drafts]), pending: [matching], server_time: "2026-12-25T11:00:04.000Z" };
  if (when === "before") {
    await serve(snapshot);
    questions.mockReturnValueOnce(deferred<QuestionList>().promise);
  }
  await act(async () => fail());
  if (when === "after") await serve(snapshot);
  expect(answer).toHaveBeenCalledOnce();
  expect(state().held?.remote).not.toBe(true);
  expect(state().held?.question.number).toBe(limit.number);
  expect(state().held?.until).toBe(performance.now() + 1000);
  expect(state().errors.size).toBe(0);
  const byKey = deferred<QuestionActionResponse>();
  const byAction = deferred<QuestionActionResponse>();
  undo.mockReturnValueOnce(byKey.promise);
  const cancelShown = vi.spyOn(api, "undoQuestionAction").mockReturnValueOnce(byAction.promise);
  act(() => { void state().undo(); });
  expect(undo).toHaveBeenCalledWith("c1", limit.number, answer.mock.calls[0][3]);
  expect(cancelShown).toHaveBeenCalledWith("c1", matching.action.action_id);
  const confirmed = { ...cancelled, action: { ...cancelled.action, action_id: matching.action.action_id } };
  await act(async () => byKey.resolve(when === "before" ? confirmed : cancelled));
  expect(state().held?.undoing).toBe(true);
  expect(state().list?.pending).toHaveLength(1);
  questions.mockResolvedValue(listOf([limit, drafts]));
  await act(async () => byAction.resolve(confirmed));
  expect(state().held).toBeUndefined();
  expect(state().away.size).toBe(0);
  expect(state().list?.open[0].number).toBe(limit.number);
});

it("does not take the previous cancellation as confirmation of an early Undo", async () => {
  const { take, state, answer, undo, serve } = await open();
  const previous = { ...limit, last_action: { ...cancelled.action, action_id: "previous" } };
  await serve(listOf([previous]));
  answer.mockReturnValueOnce(deferred<QuestionActionResponse>().promise);
  undo.mockRejectedValueOnce(refusal(503, "conversation_unconfirmed"));
  take(previous);
  await act(async () => { await state().undo(); });
  expect(state().held?.question).toBe(previous);
  expect(state().undoProblem).toMatch(/Try again/);
  await serve(listOf([{ ...limit, last_action: { ...cancelled.action, action_id: "current" } }]));
  expect(state().held).toBeUndefined();
});

it.each(["list", "reply"])("keeps an edited draft when execution is confirmed by the %s", async via => {
  const { take, state, answer, serve, questions } = await open();
  answer.mockRejectedValueOnce(new TypeError("Disconnected"));
  take(limit, 2, "Original");
  await wait();
  const entry = { ...pending, action: { ...pending.action, choice: 2, text: "Original" } };
  const executed = { ...entry.action, state: "executed" as const, can_undo: false };
  const closed = listOf([], [closedOf(limit, { state: "answered", last_action: executed, choice: 2, answer: "Original" })]);
  const post = deferred<QuestionActionResponse>();
  if (via === "list") {
    answer.mockResolvedValueOnce({ action: entry.action, server_time: serverTime });
    await serve({ ...listOf([]), pending: [entry] });
  } else {
    answer.mockReturnValueOnce(post.promise);
    take(limit, 2, "Original");
  }
  const edited = { choice: 2, text: "Edited" };
  act(() => state().drafts.set(keyOf(limit), edited));
  if (via === "list") await serve(closed);
  else {
    questions.mockResolvedValue(closed);
    await act(async () => post.resolve({ action: executed, server_time: serverTime }));
  }
  expect(state().drafts.get(keyOf(limit))).toEqual(edited);
  expect(state().missed.map(keyOf)).toEqual([keyOf(limit)]);
});

it("releases an early Undo after both replies were lost and a read confirms cancellation", async () => {
  const { take, state, answer, undo, serve } = await open();
  answer.mockRejectedValueOnce(refusal(503, "conversation_unconfirmed"));
  undo.mockRejectedValueOnce(refusal(503, "conversation_unconfirmed"));
  take();
  await act(async () => { await state().undo(); });
  await serve(listOf([{ ...limit, last_action: cancelled.action }]));
  expect(state().held).toBeUndefined();
  expect(state().away.has(keyOf(limit))).toBe(false);
  expect(state().undoProblem).toBeUndefined();
});

it("ignores a late conflict for an action already cancelled on another device", async () => {
  const { take, state, answer, serve } = await open();
  const conflict = refusal(409, "decision_in_progress");
  Object.assign(conflict.body, accepted);
  let fail!: () => void;
  answer.mockReturnValueOnce(new Promise((_, reject) => { fail = () => reject(conflict); }));
  take();
  await serve(listOf([{ ...limit, last_action: { ...cancelled.action, action_id: pending.action.action_id } }]));
  await act(async () => fail());
  expect(state().list?.pending).toHaveLength(0);
  expect(state().list?.open[0].number).toBe(limit.number);
});

it("does not discard a newer action when an older Undo arrives", async () => {
  const { take, state, answer, undo, serve, questions } = await open();
  const reply = deferred<QuestionActionResponse>();
  answer.mockResolvedValueOnce(accepted);
  undo.mockReturnValueOnce(reply.promise);
  take();
  await wait();
  act(() => { void state().undo(); });
  const newer = pendingOf(limit, "newer");
  await serve({ ...listOf([]), pending: [newer] });
  questions.mockReturnValueOnce(deferred<QuestionList>().promise);
  await act(async () => reply.resolve({ ...cancelled, action: { ...cancelled.action, action_id: pending.action.action_id } }));
  expect(state().list?.pending[0]?.action).toEqual(newer.action);
  expect(state().list?.open).toHaveLength(0);
  expect(state().held?.remote).toBe(true);
});

it.each(["pending", "executed"] as const)("reports an expired Undo for a %s answer until the action fails", async outcome => {
  const { take, state, answer, undo, serve, questions } = await open();
  answer.mockResolvedValueOnce(accepted);
  take();
  await wait();
  const error = refusal(409, "undo_expired");
  const action = { ...pending.action, state: outcome, can_undo: false };
  Object.assign(error.body, { action, server_time: serverTime });
  questions.mockResolvedValue(listOf([], [closedOf(limit, { state: "answered", last_action: action })]));
  undo.mockRejectedValueOnce(error);
  await act(async () => { await state().undo(); });
  expect(state().undoProblem).toBe("Too late to undo. Your answer was already sent.");
  expect(state().held).toBeUndefined();
  await serve(listOf([{ ...limit, last_action: { ...action, state: "failed", reason: "Inbox full" } }]));
  expect(state().undoProblem).toBeUndefined();
  expect(state().errors.get(keyOf(limit))?.message).toBe("Inbox full");
});

it.each([
  { lostUndo: false, choice: 2, text: "Carefully", missed: false },
  { lostUndo: false, choice: 1, text: "Carefully", missed: true },
  { lostUndo: false, choice: 2, text: "Another answer", missed: true },
  { lostUndo: true, choice: 2, text: "Carefully", missed: false },
])("settles an unconfirmed answer after closure ($lostUndo, $choice, $text)", async ({ lostUndo, choice, text, missed }) => {
  const { answer, undo, take, serve, state } = await open();
  answer.mockRejectedValueOnce(new TypeError("Disconnected"));
  take(limit, 2, " Carefully ");
  if (lostUndo) {
    undo.mockRejectedValueOnce(new TypeError("Disconnected"));
    await act(async () => { await state().undo(); });
  }
  await wait();
  await serve(listOf([drafts, later], [closedOf(limit, { state: "answered", choice, answer: text })]));
  expect(state().missed.map(keyOf)).toEqual(missed ? [keyOf(limit)] : []);
  expect(state().drafts.get(keyOf(limit))).toEqual(missed ? { choice: 2, text: " Carefully " } : { choice: 0, text: "" });
  expect(state().held).toBeUndefined();
  expect(answer).toHaveBeenCalledOnce();
});

it("does not offer Undo for a matching action that can no longer be cancelled", async () => {
  const { answer, take, serve, state } = await open();
  answer.mockRejectedValueOnce(new TypeError("Disconnected"));
  take();
  await wait();
  await serve({ ...listOf([]), pending: [{ ...pending, action: { ...pending.action, choice: 2, can_undo: false } }] });
  expect(state().held).toBeUndefined();
  expect(answer).toHaveBeenCalledOnce();
});

it("ranks local answers and decisions awaiting acknowledgement before server deadlines", async () => {
  const { take, serve, state, answer } = await open({ open: [limit, drafts, merge] });
  const post = deferred<QuestionActionResponse>();
  answer.mockReturnValueOnce(post.promise);
  const phone = pendingOf(drafts, "phone");
  phone.action.undo_until = "2026-12-25T11:00:06.000Z";
  await serve({ ...listOf([limit, merge]), pending: [phone] });
  take();
  expect(state().held?.question.number).toBe(limit.number);
  expect(state().held?.more).toBe(1);
  await act(async () => post.resolve(accepted));
  expect(state().held?.question.number).toBe(drafts.number);
  take(merge, 2);
  expect(state().held?.question).toBe(merge);
  expect(state().held?.more).toBe(2);
  await act(async () => { await state().undo(); });
  expect(state().held?.question.number).toBe(drafts.number);
});

it("removes expired actions from the count while the next read is in flight", async () => {
  const { serve, state, questions } = await open();
  const next = pendingOf(drafts, "other-device");
  next.action.undo_until = "2026-12-25T11:00:06.000Z";
  await serve({ ...listOf([]), pending: [pending, next] });
  questions.mockReturnValueOnce(deferred<QuestionList>().promise);
  expect(state().held?.more).toBe(1);
  await wait(5000);
  expect(state().held?.more).toBe(0);
  await wait(1000);
  expect(state().held).toBeUndefined();
});

it.each(["remote", "local"])("accepts a new answer when the list confirms a %s Undo before its reply", async source => {
  const { take, state, answer, undo, serve } = await open();
  const reply = deferred<QuestionActionResponse>();
  if (source === "remote") {
    vi.spyOn(api, "undoQuestionAction").mockReturnValueOnce(reply.promise);
    await serve({ ...listOf([]), pending: [pending] });
  } else {
    answer.mockResolvedValueOnce(accepted);
    undo.mockReturnValueOnce(reply.promise);
    take();
    await wait();
  }
  act(() => { void state().undo(); });
  expect(state().held?.undoing).toBe(true);
  const action = { ...cancelled.action, action_id: pending.action.action_id };
  const reopened = { ...limit, last_action: action };
  await serve(listOf([reopened]));
  answer.mockClear();
  take(reopened, 1, "New answer");
  await wait();
  expect(answer).toHaveBeenCalledOnce();
  const newAction = state().list?.pending[0].action;
  expect(newAction?.text).toBe("New answer");
  await act(async () => reply.resolve({ action, server_time: serverTime }));
  expect(state().list?.pending[0].action).toEqual(newAction);
  expect(state().held?.answer).toEqual({ choice: 1, text: "New answer" });
});

it("clears an expired Undo notice when a new answer can be undone", async () => {
  const { state, serve, questions } = await open();
  await serve({ ...listOf([drafts]), pending: [pending] });
  const expired = refusal(409, "undo_expired");
  const action = { ...pending.action, state: "executed" as const, can_undo: false };
  Object.assign(expired.body, { action, server_time: pending.action.undo_until });
  vi.spyOn(api, "undoQuestionAction").mockRejectedValueOnce(expired);
  const closed = closedOf(limit, { state: "answered", last_action: action });
  questions.mockResolvedValue(listOf([drafts], [closed]));
  await act(async () => { await state().undo(); });
  expect(state().undoProblem).toMatch(/Too late/);
  await serve({ ...listOf([], [closed]), pending: [pendingOf(drafts, "new")] });
  expect(state().held?.question.number).toBe(drafts.number);
  expect(state().undoProblem).toBeUndefined();
});

it("never brings Undo back when checking arrives before the decision acknowledgement", async () => {
  const { take, state, serve, decide } = await open({ open: [merge] });
  const delayed = deferred<QuestionActionResponse>();
  decide.mockReturnValueOnce(delayed.promise);
  take(merge, 2);
  await serve({ ...listOf([]), pending: [pendingMerge("checking")] });
  expect(state().held).toBeUndefined();
  await act(async () => delayed.resolve({ action: pendingMerge().action, server_time: serverTime }));
  expect(state().held).toBeUndefined();
  expect(state().list?.pending[0].action.state).toBe("checking");
});

it("uses server time for a remote decision, then takes the checking action from an expired Undo", async () => {
  const { state, serve } = await open({ open: [merge] });
  await serve({ ...listOf([]), pending: [pendingMerge()], server_time: "2026-12-25T11:00:04.000Z" });
  expect(state().held?.until).toBe(performance.now() + 1000);
  const expired = refusal(409, "undo_expired");
  Object.assign(expired.body, { action: pendingMerge("checking").action, server_time: serverTime });
  vi.spyOn(api, "undoQuestionAction").mockRejectedValueOnce(expired);
  await act(async () => { await state().undo(); });
  expect(state().held).toBeUndefined();
  expect(state().undoProblem).toBe("Too late to undo. The decision was already sent.");
  expect(state().list?.pending[0].action.state).toBe("checking");
});

it.each(["cancelled", "failed"] as const)("restores a remote Return comment once after a %s decision", async outcome => {
  const { state, serve } = await open({ open: [merge] });
  const last_action = { ...pendingMerge().action, action: "return" as const, state: outcome, text: "Fix the totals", can_undo: false };
  await serve(listOf([{ ...merge, last_action }]));
  expect(state().drafts.get(mergeKey)).toEqual({ choice: 0, text: "Fix the totals" });
  act(() => state().drafts.clear(mergeKey));
  await serve(listOf([{ ...merge, last_action }]));
  expect(state().drafts.get(mergeKey).text).toBe("");
});

it("never reuses a lost decision key for another target branch", async () => {
  const { decide, take, serve } = await open({ open: [merge] });
  decide.mockRejectedValueOnce(refusal(503, "conversation_unconfirmed"));
  take(merge, 2);
  await wait();
  const other = { ...merge, merge: { ...merge.merge, target_branch: "release" } };
  await serve(listOf([other]));
  take(other, 2);
  expect(decide.mock.calls[1][3]).not.toBe(decide.mock.calls[0][3]);
  await wait();
});

it("reports late Undo when the list shows execution before the Undo response arrives", async () => {
  const { state, serve } = await open({ open: [merge] });
  await serve({ ...listOf([]), pending: [pendingMerge()] });
  let reject!: (reason: unknown) => void;
  vi.spyOn(api, "undoQuestionAction").mockReturnValueOnce(new Promise((_, fail) => { reject = fail; }));
  act(() => { void state().undo(); });
  const executing = pendingMerge("executing");
  await serve({ ...listOf([]), pending: [executing] });
  expect(state().held).toBeUndefined();
  const expired = refusal(409, "undo_expired");
  Object.assign(expired.body, { action: executing.action, server_time: serverTime });
  await act(async () => reject(expired));
  expect(state().undoProblem).toBe("Too late to undo. The decision was already sent.");
});

it("keeps the waiting decision when an earlier acknowledgement arrives late", async () => {
  const { take, state, serve, decide, questions } = await open({ open: [merge] });
  const post = deferred<QuestionActionResponse>();
  decide.mockReturnValueOnce(post.promise);
  take(merge, 2, "Reviewed");
  const accepted = pendingMerge();
  const action = { ...accepted.action, text: "Reviewed", waiting_since: "2026-12-25T11:00:06Z" };
  const list = { ...listOf([]), pending: [{ ...accepted, action }], server_time: "2026-12-25T11:00:07Z" };
  await serve(list);
  await act(async () => post.resolve({ action: accepted.action, server_time: serverTime }));
  expect(state().held).toBeUndefined();
  expect(state().waiting).toHaveLength(1);
  expect(state().waiting[0].status).toBe("Waiting for GitLab");
  expect(state().list?.pending[0].until).toBeUndefined();
  const reads = questions.mock.calls.length;
  await wait(30_000);
  expect(questions).toHaveBeenCalledTimes(reads);
  expect(decide).toHaveBeenCalledOnce();
  questions.mockResolvedValue(listOf([]));
  await wait(30_000);
  expect(state().waiting).toHaveLength(0);
  expect(state().missed).toHaveLength(0);
  expect(state().drafts.get(mergeKey).text).toBe("");
});

it("sends large answers and decisions once without keepalive, counting outstanding UTF-8 bodies", async () => {
  const first = deferred<Response>();
  const fetch = vi.fn<(path: string, init: RequestInit) => Promise<Response>>(async () => new Response("{}"));
  fetch.mockReturnValueOnce(first.promise);
  vi.stubGlobal("fetch", fetch);
  const medium = { choice: 0, text: "🌍".repeat(8000) };
  const pending = api.answerQuestion("c1", 17, medium, "a");
  const decision = { action: "return" as const, sha: "head", target_branch: "main", text: medium.text };
  await api.decideMergeRequest("c1", 18, decision, "b");
  first.resolve(new Response("{}"));
  await pending;
  await api.decideMergeRequest("c1", 19, decision, "c");
  const text = "🌍".repeat(20000);
  await api.decideMergeRequest("c1", 20, { ...decision, text }, "d");
  fetch.mockRejectedValueOnce(new TypeError("connection lost"));
  await expect(api.answerQuestion("c1", 21, { choice: 0, text }, "e")).rejects.toThrow("connection lost");
  expect(fetch.mock.calls.map(([, init]) => init.keepalive)).toEqual([true, false, true, false, false]);
  for (const [, init] of fetch.mock.calls.slice(-2)) {
    expect(JSON.parse(String(init.body))).toMatchObject({ text, undo: true });
  }
});
