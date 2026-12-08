// @vitest-environment jsdom
import { act, renderHook } from "@testing-library/react";
import { describe, expect, it, vi } from "vitest";
import { effectiveCodexState, observeIntegrations, selectCodexConnection, useCodexConnection } from "./codexConnection";

describe("Codex connection freshness", () => {
  it("uses elapsed delivery time and ignores browser wall-clock skew", () => {
    const initial = { gitlab: false, codex_connection: { state: "not_connected" as const, can_launch: false } };
    const received = observeIntegrations(initial, {
      gitlab: false,
      codex_connection: {
        state: "connected", can_launch: true,
        generation: "g",
        revision: 7,
        credential_revision: 3,
        fresh_until: "2099-01-01T00:00:00Z",
        fresh_for_ms: 120_000,
      },
    }, 5_000);
    expect(effectiveCodexState(received.codex_connection, 124_999)).toBe("connected");
    expect(effectiveCodexState(received.codex_connection, 125_000)).toBe("unavailable");
  });

  it("does not extend a confirmation when the same revision is delivered again", () => {
    const first = observeIntegrations(
      { gitlab: false, codex_connection: { state: "not_connected", can_launch: false } },
      { gitlab: false, codex_connection: { state: "connected", can_launch: true, generation: "g", revision: 7, credential_revision: 3, fresh_for_ms: 120_000 } },
      1_000,
    );
    const replay = observeIntegrations(first, {
      gitlab: false,
      codex_connection: { state: "connected", can_launch: true, generation: "g", revision: 7, credential_revision: 3, fresh_for_ms: 20_000 },
    }, 100_000);
    expect(replay.codex_connection.client_observed_at).toBe(1_000);
    expect(replay.codex_connection.fresh_for_ms).toBe(120_000);
    expect(effectiveCodexState(replay.codex_connection, 121_000)).toBe("unavailable");
  });

  it("fails closed when the server does not provide a relative lifetime", () => {
    const status = { state: "connected" as const, can_launch: true, client_observed_at: 0 };
    expect(effectiveCodexState(status, 0)).toBe("unavailable");
    expect(selectCodexConnection(status, 0)).toMatchObject({
      state: "unavailable", canLaunch: false,
      message: "The Codex connection could not be verified.",
    });
  });

  it("explains client-side expiry of a previously connected snapshot", () => {
    const status = { state: "connected" as const, reason: "", can_launch: true, fresh_for_ms: 100, client_observed_at: 10 };
    expect(selectCodexConnection(status, 110)).toMatchObject({
      state: "unavailable", reason: "verification_stale", canLaunch: false,
      message: "The last Codex verification expired.",
    });
  });

  it("does not attribute a degraded workspace read to owner verification expiry", () => {
    const status = {
      state: "connected" as const, reason: "", can_launch: true,
      client_observed_at: 0, fresh_for_ms: 600_000, client_fresh_until: 300, client_source_healthy: false,
    };
    expect(selectCodexConnection(status, 400)).toMatchObject({
      state: "unavailable", canLaunch: false, action: "check",
      message: "The Codex connection could not be verified.",
    });
    expect(selectCodexConnection(status, 600_000).message).toBe("The Codex connection could not be verified.");
    expect(selectCodexConnection({ ...status, state: "unavailable", reason: "verification_stale", can_launch: false }, 600_000)).toMatchObject({
      state: "unavailable", reason: "verification_stale", canLaunch: false,
      message: "The last Codex verification expired.",
    });
  });

  it("does not call a healthy workspace lease an owner expiry without a verified owner lifetime", () => {
    expect(selectCodexConnection({
      state: "connected", can_launch: true, client_fresh_until: 100, client_source_healthy: true,
    }, 100)).toMatchObject({ state: "unavailable", reason: "", canLaunch: false });
  });

  it("closes launch on every degraded heartbeat between clock ticks", () => {
    vi.useFakeTimers();
    let now = 0;
    const clock = vi.spyOn(performance, "now").mockImplementation(() => now);
    const connected = { state: "connected" as const, can_launch: true, fresh_for_ms: 10_000, client_observed_at: 0 };
    const { result, rerender, unmount } = renderHook(useCodexConnection, { initialProps: connected as Parameters<typeof useCodexConnection>[0] });
    try {
      expect(result.current.canLaunch).toBe(true);
      now = 1_250;
      rerender({ ...connected, client_fresh_until: now, client_source_healthy: false });
      expect(result.current).toMatchObject({ state: "unavailable", reason: "", canLaunch: false });
      act(() => vi.advanceTimersByTime(1_000));
      now = 1_750;
      rerender({ ...connected, client_fresh_until: now, client_source_healthy: false });
      expect(result.current).toMatchObject({ state: "unavailable", reason: "", canLaunch: false });
      rerender(connected);
      expect(result.current.canLaunch).toBe(true);
      now = 10_000;
      act(() => vi.advanceTimersByTime(1_000));
      expect(result.current).toMatchObject({ state: "unavailable", reason: "verification_stale", canLaunch: false });
    } finally {
      unmount();
      clock.mockRestore();
      vi.useRealTimers();
    }
  });

  it.each([
    ["refresh_unconfirmed", "Codex could not confirm the credential refresh."],
    ["access_expired", "Codex could not confirm that the access credential will stay valid long enough."],
    ["verification_timeout", "Codex verification timed out."],
    ["projection_publication_timeout", "The verified Codex credentials could not be published in time."],
    ["owner_instance_superseded", "A newer Codex connection owner took over credential publication."],
    ["PRIVATE_PROVIDER_TEXT", "The Codex connection could not be verified."],
  ])("explains a confirmed unavailable status with reason %s", (reason, message) => {
    expect(selectCodexConnection({ state: "unavailable", can_launch: false, reason }, 0)).toMatchObject({
      state: "unavailable", message, action: "check",
    });
  });

  it.each([
  [{ state: "not_connected" as const, can_launch: false }, "connect", false],
  [{ state: "reconnect_required" as const, can_launch: false, reason: "migration_required" }, "reconnect", false],
  [{ state: "checking" as const, can_launch: false }, "resume", false],
  [{ state: "unavailable" as const, can_launch: false }, "check", false],
  [{ state: "unavailable" as const, can_launch: false, reason: "owner_missing" }, "check", false],
  [{ state: "connected" as const, can_launch: true, fresh_for_ms: 10_000, client_observed_at: 0 }, null, true],
  ])("selects one launch policy for %o", (status, action, canLaunch) => {
  const selected = selectCodexConnection(status, 1);
  expect(selected.action).toBe(action);
  expect(selected.canLaunch).toBe(canLaunch);
  });
});

it("orders recovery observations by persisted revision and binds freshness to instance", () => {
 const previous = {gitlab:true,codex_connection:{state:"checking" as const, can_launch: false,reason:"owner_recovering",generation:"g",instance_id:"new",revision:12,runtime_revision:1,credential_revision:2}};
 const stale = {gitlab:true,codex_connection:{state:"connected" as const, can_launch: true,generation:"g",instance_id:"old",revision:11,runtime_revision:900,credential_revision:2,fresh_for_ms:120000}};
 expect(observeIntegrations(previous,stale,10)).toBe(previous);
 const ready = observeIntegrations(previous,{gitlab:true,codex_connection:{...previous.codex_connection,state:"connected", can_launch: true,revision:13,fresh_for_ms:120000}},20);
 expect(effectiveCodexState(ready.codex_connection,21)).toBe("connected");
 expect(selectCodexConnection(previous.codex_connection).message).toBe("Restoring Codex connection");
 expect(selectCodexConnection({state:"unavailable", can_launch: false,reason:"owner_recovery_blocked",recovery_reason:"predecessor_stop_unconfirmed"})).toMatchObject({action:"check",canLaunch:false,message:"Codex recovery blocked (predecessor_stop_unconfirmed)."});
});
it("does not refresh an unchanged runtime observation when persistence advances",()=>{
 const first=observeIntegrations({gitlab:true,codex_connection:{state:"not_connected", can_launch: false}}, {gitlab:true,codex_connection:{state:"connected", can_launch: true,generation:"g",instance_id:"i",revision:10,runtime_revision:2,credential_revision:1,fresh_for_ms:100}},10);
 const replay=observeIntegrations(first,{gitlab:true,codex_connection:{...first.codex_connection,revision:11,fresh_for_ms:100}},90);
 expect(effectiveCodexState(replay.codex_connection,111)).toBe("unavailable");
});
