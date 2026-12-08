import {flushDiagnosticBatch} from "./diagnosticBatch.test.fixtures";
// @vitest-environment jsdom
import {afterEach, beforeEach, expect, it, vi} from "vitest";
import {api} from "./api";
import {clearConnectionDiagnostics} from "./connectionDiagnostics";

const operation = "initial-aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa";
const sandbox = "bbbbbbbbbbbbbbbbbbbbbbbb";
let events: any[];
beforeEach(() => { clearConnectionDiagnostics(); events = []; });
afterEach(() => { vi.unstubAllGlobals(); clearConnectionDiagnostics(); });
function fetchBoundary(create: (init: RequestInit) => Promise<unknown>) {
  vi.stubGlobal("fetch", vi.fn(async (path, init) => {
    if (path === "/api/v1/diagnostics/codex-connection") {
      events.push(...JSON.parse(init.body).events);
      return new Response(null, {status: 204});
    }
    return create(init);
  }));
}
function submit(signal?: AbortSignal) {
  return api.createSession(undefined, [], {id: "default", revision: 1}, {
    operation_id: operation, title: "PRIVATE_TITLE", launch_kind: "terminal", argv: ["PRIVATE_ARGV"],
    working_dir: "/PRIVATE_PATH", environment: ["PRIVATE_ENV"],
  }, "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa", signal);
}
it("reports HTTP 202 as acceptance of the same operation, not readiness", async () => {
  fetchBoundary(async () => new Response(JSON.stringify({session: {id: sandbox, status: "provisioning"}}), {
    status: 202, headers: {"X-Request-ID": "cccccccccccccccccccccccc"},
  }));
  expect(await submit()).toMatchObject({session: {id: sandbox, status: "provisioning"}});
  await flushDiagnosticBatch();
  await vi.waitFor(() => expect(events.filter(e => e.event === "action_result")).toHaveLength(1));
  expect(events).toContainEqual(expect.objectContaining({event: "action_request", operation_id: operation, outcome: "sent"}));
  expect(events).toContainEqual(expect.objectContaining({event: "action_result", operation_id: operation, sandbox_id: sandbox,
    http_request_id: "cccccccccccccccccccccccc", http_status: 202, outcome: "accepted", elapsed_ms: expect.any(Number)}));
  expect(JSON.stringify(events)).not.toContain("PRIVATE_");
});
it.each([
  ["workspace_accepted", "AbortError", "canceled", "workspace_accepted"],
  ["submission_disposed", "AbortError", "canceled", "submission_disposed"],
  ["request_timeout", "AbortError", "timeout", "request_timeout"],
  ["PRIVATE_CANCEL_REASON", "AbortError", "canceled", "request_aborted"],
  [undefined, "AbortError", "canceled", "abort_unconfirmed"],
  [undefined, "TimeoutError", "timeout", "request_timeout"],
  [undefined, "TypeError", "transport_error", undefined],
])("classifies rejection with bounded origin %s / %s", async (origin, name, outcome, cancellation_reason) => {
  const controller = new AbortController();
  const error = name === "TypeError" ? new TypeError("PRIVATE_NETWORK_URL") : new DOMException("PRIVATE_ERROR_DETAIL", name);
  fetchBoundary(async () => { if (origin) controller.abort(origin); throw error; });
  await expect(submit(controller.signal)).rejects.toBe(error);
  await flushDiagnosticBatch();
  await vi.waitFor(() => expect(events.filter(e => e.event === "action_result")).toHaveLength(1));
  const result = events.find(e => e.event === "action_result");
  expect(result).toMatchObject({outcome, operation_id: operation, elapsed_ms: expect.any(Number)});
  expect(result.cancellation_reason).toBe(cancellation_reason);
  expect(events.some(e => e.event === "creation_accepted")).toBe(false);
  expect(result.sandbox_id).toBeUndefined();
  expect(JSON.stringify(events)).not.toContain("PRIVATE_");
});
it("preserves cancellation while consuming an HTTP response body", async () => {
  const controller = new AbortController();
  const error = new DOMException("PRIVATE_BODY_DETAIL", "AbortError");
  fetchBoundary(async () => ({status: 202, ok: true, headers: new Headers({"X-Request-ID": "cccccccccccccccccccccccc"}), json: async () => {controller.abort("workspace_accepted"); throw error;}}));
  await expect(submit(controller.signal)).rejects.toBe(error);
  await flushDiagnosticBatch();
  await vi.waitFor(() => expect(events).toContainEqual(expect.objectContaining({event: "action_result", outcome: "canceled", cancellation_reason: "workspace_accepted", operation_id: operation, http_status: 202, http_request_id: "cccccccccccccccccccccccc"})));
  expect(events.some(e => e.outcome === "accepted")).toBe(false);
});
it.each([undefined, false, true])("serializes one agent permission choice: %s", async (full) => {
  let body: any;
  fetchBoundary(async (init) => { body = JSON.parse(String(init.body)); return new Response(JSON.stringify({session:{id:sandbox}}),{status:202}); });
  await api.createSession(undefined, [], {id:'default',revision:1}, undefined, 'permission-key', undefined, full);
  expect(body.agent_full_access).toBe(full ?? false);
});
