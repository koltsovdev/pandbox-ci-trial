// @vitest-environment jsdom
import { afterEach, expect, it, vi } from "vitest";
import { requestCreation } from "./creation";
import type { PendingCreation } from "./preferences";

afterEach(() => { vi.unstubAllGlobals(); });

const primary = { kind: "claude" as const, model: "opus", effort: "high" };
const peer = { kind: "codex" as const, model: "sol", effort: "medium" };
const pending: PendingCreation = { owner: "owner", key: "pair-key", initialOperation: "initial", state: "submitting", headless: primary,
  draft: { repository: "42", launch: "claude", profile: { id: "default", revision: 1 }, agentFullAccess: false } };

it("sends the same participants with the same key on every attempt", async () => {
  const fetch = vi.fn(async (_path: string, _init?: RequestInit) => new Response(
    JSON.stringify({ conversation: { id: "conversation", session_id: "sandbox" } }), { status: 201, headers: { "Content-Type": "application/json" } }));
  vi.stubGlobal("fetch", fetch);
  const sent = () => {
    const [path, init] = fetch.mock.lastCall!;
    return { path, key: new Headers(init?.headers).get("Idempotency-Key"), participants: JSON.parse(String(init?.body)).participants };
  };
  const pair = { path: "/v1/conversations", key: "pair-key", participants: [{ role: "primary", agent: primary }, { role: "peer", agent: peer }] };
  await requestCreation({ ...pending, peer }, new AbortController().signal);
  expect(sent()).toEqual(pair);
  await requestCreation({ ...pending, peer, state: "checking" }, new AbortController().signal);
  expect(sent()).toEqual(pair);
  await requestCreation(pending, new AbortController().signal);
  // A pending create of an earlier version names no choice: questions are off.
  expect(JSON.parse(String(fetch.mock.lastCall![1]?.body))).not.toHaveProperty("ask_questions");
  await requestCreation({ ...pending, askQuestions: false }, new AbortController().signal);
  expect(JSON.parse(String(fetch.mock.lastCall![1]?.body))).not.toHaveProperty("ask_questions");
  await requestCreation({ ...pending, askQuestions: true }, new AbortController().signal);
  expect(JSON.parse(String(fetch.mock.lastCall![1]?.body)).ask_questions).toBe(true);
  // A retry repeats the access of its own request: another value for the same key is a conflict.
  expect(JSON.parse(String(fetch.mock.lastCall![1]?.body)).agent_full_access).toBe(false);
  expect(sent().participants).toEqual([{ role: "primary", agent: primary }]);
});
