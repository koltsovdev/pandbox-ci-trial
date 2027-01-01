// @vitest-environment jsdom
import { streamDisconnected } from "./browserPerformance";
import { act, cleanup, renderHook } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { clearConnectionDiagnostics, diagnoseConnection, enableFeedOpens, feedOpenEpoch, reportFeedOpen } from "./connectionDiagnostics";
import { withinBudget } from "./diagnosticBatch";
import { useEffectiveCodexState } from "./features/auth/codexConnection";
let requests: any[] = [];
let now = 0;
const events=()=>requests.flatMap(body=>body.events);
async function minute() {
  now+=60000;
  await act(async()=>{await vi.advanceTimersByTimeAsync(60000)});
}
beforeEach(()=>{
  vi.useFakeTimers();now=0;vi.spyOn(performance,"now").mockImplementation(()=>now);
  clearConnectionDiagnostics();requests=[];
  vi.stubGlobal("fetch",vi.fn(async(_path,init)=>{requests.push(JSON.parse(init.body));return {ok:true,status:204}}));
});
afterEach(()=>{cleanup();enableFeedOpens(false);clearConnectionDiagnostics();vi.useRealTimers();vi.restoreAllMocks();vi.unstubAllGlobals()});
it("batches monotonic expiry evidence without changing effective state",async()=>{
  const status={state:"connected" as const, can_launch: true,generation:"aaaaaaaaaaaaaaaaaaaaaaaa",revision:50,runtime_revision:12836,credential_revision:1,fresh_for_ms:5000,client_observed_at:0};
  diagnoseConnection("workspace_received",{server_state:"connected",connection_generation:status.generation,runtime_auth_revision:12836,persisted_connection_revision:50,credential_revision:1,fresh_for_ms:5000});
  const hook=renderHook(()=>useEffectiveCodexState(status));expect(hook.result.current).toBe("connected");
  now=5000;await act(async()=>{await vi.advanceTimersByTimeAsync(1000)});
  expect(hook.result.current).toBe("unavailable");expect(requests).toHaveLength(0);
  await minute();
  expect(events().find(event=>event.event==="connection_expired")).toMatchObject({state:"unavailable",elapsed_ms:5000,last_received_connection_revision:50,last_received_age_ms:5000});
});
it("caps the queue and one-minute HTTP budget including visibility flushes",async()=>{
  const auth=vi.fn();window.addEventListener("pandbox-session-lost",auth);
  for(let i=0;i<150;i++) diagnoseConnection("action_request",{endpoint_category:"sandbox_creation",outcome:"sent",reason_code:"PRIVATE_TOKEN",state:"PRIVATE_ACCOUNT",...({prompt:"PRIVATE_PROMPT"} as any)});
  expect(requests).toHaveLength(0);await minute();expect(requests).toHaveLength(1);
  expect(events().length).toBeLessThanOrEqual(20);
  expect(new TextEncoder().encode(JSON.stringify(requests[0])).byteLength).toBeLessThanOrEqual(16384);
  expect(events().find(event=>event.event==="browser_traffic_stats").traffic.diagnostics_dropped).toBeGreaterThan(0);
  for(let i=0;i<20;i++) document.dispatchEvent(new Event("visibilitychange"));
  await Promise.resolve();expect(requests).toHaveLength(1);expect(auth).not.toHaveBeenCalled();
  expect(JSON.stringify(requests)).not.toContain("PRIVATE_");window.removeEventListener("pandbox-session-lost",auth);
});
it("reports how many observations the one-minute batch carried",async()=>{
  for(let i=0;i<3;i++) diagnoseConnection("action_request",{endpoint_category:"sandbox_creation",outcome:"sent"});
  await minute();expect(requests).toHaveLength(1);
  const stats=events().find(event=>event.event==="browser_traffic_stats");
  expect(stats.traffic.diagnostics_sent).toBe(events().length-1);
  expect(stats.traffic.diagnostics_sent).toBeGreaterThanOrEqual(3);
});
it("preserves distinct operation acceptances and removes private cancellation metadata",async()=>{
  for(const operation of ["initial-aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa","initial-bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb"]){
    for(let repeat=0;repeat<2;repeat++) diagnoseConnection("creation_accepted",{endpoint_category:"sandbox_creation",outcome:"accepted",operation_id:operation,sandbox_id:"cccccccccccccccccccccccc",acceptance_source:"workspace"});
  }
  diagnoseConnection("action_result",{operation_id:"initial-PRIVATE_OPERATION",acceptance_source:"PRIVATE_SOURCE",...({request_body:"PRIVATE_BODY"} as any)});
  await minute();expect(events().filter(event=>event.event==="creation_accepted")).toHaveLength(2);expect(JSON.stringify(requests)).not.toContain("PRIVATE_");
});
it("drops failed batches without retries and clears old auth context",async()=>{
  vi.stubGlobal("fetch",vi.fn(async(_path,init)=>{requests.push(JSON.parse(init.body));return {ok:false,status:503}}));
  diagnoseConnection("action_request",{outcome:"sent"});await minute();expect(requests).toHaveLength(1);
  now+=1000;await vi.advanceTimersByTimeAsync(1000);expect(requests).toHaveLength(1);
  clearConnectionDiagnostics();await minute();expect(requests).toHaveLength(1);
  diagnoseConnection("action_result",{outcome:"completed"});await minute();expect(requests).toHaveLength(2);
  expect(requests[1].events.some((event:any)=>event.event==="action_request")).toBe(false);
});

it("keeps the latest feed observation without accepting arbitrary labels or content", async () => {
  const fields = {
    sandbox_id: "1234567890abcdef12345678", conversation_id: "abcdef1234567890abcdef12",
    history_pages: 1, history_posts: 3, history_before: 42, history_floor: 0, history_older: true,
    history_fills: false, history_button: false, history_first_continuation: true,
    history_reason: "away_from_top" as const,
  };
  diagnoseConnection("history_settled", fields);
  diagnoseConnection("history_settled", fields);
  diagnoseConnection("history_settled", { ...fields, history_button: true, history_reason: "stalled" });
  diagnoseConnection("history_settled", { ...fields, conversation_id: "PRIVATE_TEXT",
    history_reason: "PRIVATE_REASON" as never });
  await minute();
  const records = events().filter(event => event.event === "history_settled");
  // One queued record per conversation keeps only its latest settled state.
  expect(records).toHaveLength(2);
  expect(records[0]).toMatchObject({ ...fields, history_button: true, history_reason: "stalled" });
  expect(records[1]).not.toHaveProperty("conversation_id");
  expect(records[1]).not.toHaveProperty("history_reason");
  expect(JSON.stringify(records)).not.toContain("PRIVATE");
});

// The 15,500-byte batch budget can run out well before the 19 slots. Feed
// history then gives way as it does for a slot: with or without it the same
// connection events are sent, in the order they were accepted, and the
// history counts as dropped. A large record that does not fit does not stop
// smaller later ones.
it("spends the batch byte budget on connection events before feed history", async () => {
  const hex = "a".repeat(64), big = Number.MAX_SAFE_INTEGER, at = "2026-12-18T00:00:00.000Z";
  const large = (index: number) => ({
    auth_transition_id: big, auth_generation: big, auth_challenge_id: big, runtime_auth_revision: big,
    persisted_connection_revision: big, credential_revision: big, workspace_sequence: big, dropped_count: big,
    fresh_for_ms: big, elapsed_ms: big, http_status: 504, stream_id: hex, http_request_id: hex,
    connection_generation: hex, runtime_incarnation: hex, operation_id: "initial-" + String(index).padStart(64, "0"),
    checked_at: at, last_success_at: at, fresh_until: at, access_expires_at: at, last_observed_at: at,
    cursor: "c".repeat(192), profile_id: hex, sandbox_id: hex, conversation_id: hex,
    auth_decision: "verification_confirmed", state: "reconnect_required", server_state: "reconnect_required",
    reason_code: "provider_rate_limited", outcome: "same_confirmation", endpoint_category: "profile_preparation",
    error_code: "codex_connection_unavailable", workspace_state: "resynchronizing",
    blocked_reason: "confirmation_ignored_workspace", frame_type: "resource.upsert",
    recovery_reason: "private_home_identity_mismatch", cancellation_reason: "submission_disposed",
    acceptance_source: "workspace", source_health: "degraded",
  });
  const batch = async (history: boolean) => {
    clearConnectionDiagnostics(); requests = [];
    // Every later record carries the last received confirmation as well, so
    // the history record is larger than any short connection record.
    diagnoseConnection("workspace_received", { server_state: "connected", connection_generation: hex,
      runtime_auth_revision: big, persisted_connection_revision: big, credential_revision: big, fresh_for_ms: big });
    if (history) diagnoseConnection("history_settled", {
      sandbox_id: hex.slice(0, 24), conversation_id: hex.slice(0, 24), history_pages: 3, history_posts: 120,
      history_before: 4000, history_floor: 0, history_older: true, history_fills: true, history_button: false,
      history_first_continuation: false, history_reason: "away_from_top" });
    for (let index = 0; index < 5; index++) diagnoseConnection("action_request", large(index));
    diagnoseConnection("workspace_state", { workspace_state: "offline" });
    diagnoseConnection("action_request", large(5));
    for (let index = 1; index <= 10; index++)
      diagnoseConnection("workspace_state", { workspace_state: index % 2 ? "live" : "offline" });
    await minute();
    expect(requests).toHaveLength(1);
    expect(new TextEncoder().encode(JSON.stringify(requests[0])).byteLength).toBeLessThanOrEqual(16384);
    const sent = events();
    return {
      connection: sent.filter(record => !["browser_traffic_stats", "history_settled"].includes(record.event))
        .map(record => ({ ...record, browser_id: undefined })),
      history: sent.filter(record => record.event === "history_settled"),
      dropped: sent.find(record => record.event === "browser_traffic_stats").traffic.diagnostics_dropped,
    };
  };
  // 18 records without history and exactly 19 with it: bytes, not slots, limit the batch.
  const without = await batch(false);
  const operations = without.connection.map(record => record.operation_id);
  expect(without.dropped).toBeGreaterThan(0);
  expect(operations).not.toContain(large(5).operation_id);
  expect(without.connection.filter(record => record.event === "workspace_state").length).toBeGreaterThan(1);
  const withHistory = await batch(true);
  expect(withHistory.connection).toEqual(without.connection);
  expect(withHistory.history).toHaveLength(0);
  expect(withHistory.dropped).toBe(without.dropped + 1);
});

// History that fits stays where it was accepted, between connection events.
it("keeps fitting feed history in place between two connection events", async () => {
  const history = { event: "history_settled", conversation_id: "abcdef1234567890abcdef12" };
  const before = { event: "workspace_state" }, after = { event: "action_request" };
  expect(withinBudget([before, history, after], 15500)).toEqual([before, history, after]);
  diagnoseConnection("workspace_state", { workspace_state: "offline" });
  diagnoseConnection("history_settled", { conversation_id: "abcdef1234567890abcdef12", history_posts: 3 });
  diagnoseConnection("action_request", { outcome: "sent" });
  await minute();
  expect(events().map(event => event.event)).toEqual(["workspace_state", "history_settled", "action_request", "browser_traffic_stats"]);
  expect(events().find(event => event.event === "browser_traffic_stats").traffic.diagnostics_dropped).toBe(0);
});

// Feed history counts go out only as exact non-negative safe integers, so
// one bad count never costs the connection events of the same batch.
it("sends feed history counts only as exact non-negative safe integers", async () => {
  const conversation = "abcdef1234567890abcdef12", other = "1234567890abcdef12345678";
  diagnoseConnection("workspace_state", { workspace_state: "offline" });
  diagnoseConnection("history_settled", { conversation_id: conversation, history_pages: 0, history_posts: -1,
    history_before: Number.MAX_SAFE_INTEGER, history_floor: Number.MAX_SAFE_INTEGER + 1 });
  diagnoseConnection("history_settled", { conversation_id: other, history_pages: 2.5, history_posts: 7,
    history_before: Number.NaN, history_floor: Number.POSITIVE_INFINITY });
  await minute();
  const [state, first, second] = events();
  expect(state).toMatchObject({ event: "workspace_state", workspace_state: "offline" });
  expect(first).toMatchObject({ conversation_id: conversation, history_pages: 0, history_before: Number.MAX_SAFE_INTEGER });
  expect(first).not.toHaveProperty("history_posts");
  expect(first).not.toHaveProperty("history_floor");
  expect(second).toMatchObject({ conversation_id: other, history_posts: 7 });
  for (const key of ["history_pages", "history_before", "history_floor"]) expect(second).not.toHaveProperty(key);
});

// Feed opening samples go out only while Manager enables them, after the
// batch's own events, and each sample once.
it("sends feed opening samples only while enabled, without changing the other events", async () => {
  const sample = { entry: "sidebar", outcome: "shown", elapsed_ms: 900 } as const;
  expect(feedOpenEpoch()).toBeUndefined();
  reportFeedOpen(sample, 0);
  enableFeedOpens(true);
  const epoch = feedOpenEpoch()!;
  for (let index = 0; index < 10; index++) reportFeedOpen({ ...sample, elapsed_ms: index }, epoch);
  diagnoseConnection("workspace_state", { workspace_state: "offline" });
  await minute();
  const [state, stats] = events();
  expect(state).toMatchObject({ event: "workspace_state", workspace_state: "offline" });
  expect(stats).toMatchObject({ event: "browser_traffic_stats", feed_opens_completed: 10, feed_opens_dropped: 2 });
  expect(stats.feed_opens.map((item: { elapsed_ms: number }) => item.elapsed_ms)).toEqual([0, 1, 2, 3, 4, 5, 6, 7]);
  await minute();
  expect(requests).toHaveLength(2);
  expect(requests[1].events.at(-1)).not.toHaveProperty("feed_opens");
  expect(requests[1].events.at(-1)).not.toHaveProperty("feed_opens_completed");
  // A new diagnostics context drops what was collected and every report from
  // the old one, but keeps Manager's answer until the next explicit one.
  reportFeedOpen({ ...sample, elapsed_ms: 101 }, epoch);
  clearConnectionDiagnostics();
  reportFeedOpen({ ...sample, elapsed_ms: 102 }, epoch);
  const next = feedOpenEpoch()!;
  expect(next).not.toBe(epoch);
  reportFeedOpen({ ...sample, elapsed_ms: 103 }, next);
  await minute();
  expect(requests).toHaveLength(3);
  expect(requests[2].events.at(-1)).toMatchObject({ feed_opens_completed: 1, feed_opens_dropped: 0, feed_opens: [{ elapsed_ms: 103 }] });
  enableFeedOpens(false);
  expect(feedOpenEpoch()).toBeUndefined();
  reportFeedOpen({ ...sample, elapsed_ms: 104 }, next);
  await minute(); await minute();
  expect(JSON.stringify(requests.slice(3))).not.toContain("feed_opens");
});

it("reports overflow without retaining more than one bounded minute", async () => {
  enableFeedOpens(true);
  for (let i = 0; i < 120; i++) streamDisconnected("workspace");
  await minute();
  expect(events().at(-1).performance).toHaveLength(96);
  expect(events().at(-1).performance_dropped).toBe(24);
  await minute();
  expect(events().at(-1)).not.toHaveProperty("performance");
});
