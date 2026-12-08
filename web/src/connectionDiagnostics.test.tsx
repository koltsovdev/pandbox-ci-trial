// @vitest-environment jsdom
import { act, cleanup, renderHook } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { clearConnectionDiagnostics, diagnoseConnection } from "./connectionDiagnostics";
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
afterEach(()=>{cleanup();clearConnectionDiagnostics();vi.useRealTimers();vi.restoreAllMocks();vi.unstubAllGlobals()});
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
