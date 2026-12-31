// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import {
  setAccessPhase,
  advanceAuthGeneration,
  confirmAccessReady,
  invalidateIdentity,
} from "./features/auth/authContext";
import {
  WorkspaceCoordinator,
  resetAutomaticNetworkBudgetForTests,
  type WorkspaceProjection,
} from "./workspaceStream";
import { takeBrowserTraffic, utf8ByteLength } from "./trafficStats";
import { observeIntegrations, selectCodexConnection } from "./features/auth/codexConnection";
import { connectedLimits } from "./features/subscription-limits/subscriptionLimits";
import type { IntegrationStatus } from "./api";

class FakeSocket {
  static instances: FakeSocket[] = [];
  listeners = new Map<string, Array<(event: any) => void>>();
  sent: string[] = [];
  readyState = 0;
  constructor(
    public url: string,
    public protocol: string,
  ) {
    FakeSocket.instances.push(this);
  }
  addEventListener(type: string, listener: (event: any) => void) {
    this.listeners.set(type, [...(this.listeners.get(type) ?? []), listener]);
  }
  emit(type: string, event: any = {}) {
    for (const listener of this.listeners.get(type) ?? []) listener(event);
  }
  open() {
    this.readyState = 1;
    this.emit("open");
  }
  message(value: unknown) {
    this.emit("message", { data: JSON.stringify(value) });
  }
  send(value: string) {
    this.sent.push(value);
  }
  close(code = 1000) {
    this.readyState = 3;
    this.emit("close", { code });
  }
}

const session = {
  id: "sandbox", display_title: "Sandbox sandbox",
  capabilities: [],
  status: "ready",
  created_at: "2026-09-14T00:00:00Z",
};
const terminal = {
  id: "tab",
  session_id: "sandbox",
  generation: 1,
  title: "Codex",
  state: "running",
  controller_epoch: 1,
  display_state: "live",
  runtime_incarnation: "runtime",
};

describe("WorkspaceCoordinator", () => {
  const activeCoordinators: WorkspaceCoordinator[] = [];
  beforeEach(() => {
    setAccessPhase("ready");
    resetAutomaticNetworkBudgetForTests();
    FakeSocket.instances = [];
    sessionStorage.clear();
    vi.stubGlobal("WebSocket", FakeSocket);
  });
  afterEach(() => {
    for (const coordinator of activeCoordinators.splice(0)) coordinator.stop();
    setAccessPhase("ready");
    vi.unstubAllGlobals();
    vi.useRealTimers();
    vi.restoreAllMocks();
  });

  it("refreshes both settings on snapshots and only the changed setting on a revision", () => {
    vi.useFakeTimers();
    const refresh = vi.fn();
    const groups = vi.fn();
    const coordinator = new WorkspaceCoordinator("owner", () => {}, refresh, groups);
    activeCoordinators.push(coordinator);
    coordinator.start();
    const socket = FakeSocket.instances[0];
    socket.open();
    const snapshot = { epoch: "views", snapshot_id: "initial", snapshot_boundary: 0 };
    socket.message({ ...snapshot, type: "snapshot.begin" });
    expect(refresh).not.toHaveBeenCalled();
    socket.message({ ...snapshot, type: "snapshot.end" });
    const signal = { epoch: "views", type: "resource.upsert", kind: "owner_view", id: "owner" };
    socket.message({ ...signal, sequence: 1, data: { revision: 7 } });
    socket.message({ ...signal, sequence: 2, data: { revision: 8 } });
    socket.message({ ...signal, kind: "session_groups", sequence: 3, data: { revision: 4 } });
    const replacement = { ...snapshot, snapshot_id: "next", snapshot_boundary: 3 };
    socket.message({ ...replacement, type: "snapshot.begin" });
    socket.message({ ...replacement, type: "snapshot.end" });
    expect(refresh.mock.calls).toEqual([[], [7], [8], []]);
    expect(groups.mock.calls).toEqual([[], [4], []]);
    expect(socket.readyState).toBe(1);
  });

  it("publishes closure and removals only with their resource delta", () => {
    vi.useFakeTimers();
    const publications: WorkspaceProjection[] = [];
    const coordinator = new WorkspaceCoordinator("owner", (projection) => publications.push(projection));
    activeCoordinators.push(coordinator);
    coordinator.start();
    const socket = FakeSocket.instances[0];
    socket.open();
    const snapshot = { epoch: "removals", snapshot_id: "initial", snapshot_boundary: 0 };
    socket.message({ ...snapshot, type: "snapshot.begin" });
    socket.message({ ...snapshot, type: "snapshot.chunk", kind: "session", data: session });
    socket.message({ ...snapshot, type: "snapshot.chunk", kind: "terminal", data: terminal });
    socket.message({ ...snapshot, type: "snapshot.end", cursor: "removals:0" });
    socket.message({ type: "resource.upsert", epoch: "removals", sequence: 1, cursor: "removals:1", kind: "terminal",
      data: { ...terminal, state: "ended", closed_at: "2026-09-15T00:00:00Z" } });
    socket.message({ type: "resource.remove", epoch: "removals", sequence: 2, cursor: "removals:2", kind: "session", id: session.id });
    vi.advanceTimersByTime(20);
    expect(publications.at(-1)?.closedTerminals).toEqual([{ id: terminal.id, session_id: session.id }]);
    expect(publications.at(-1)?.removedSessionIDs).toEqual([session.id]);
    socket.message({ type: "heartbeat", epoch: "removals", sequence: 2, cursor: "removals:2", fresh_for_ms: { runtime: 100 } });
    expect(publications.at(-1)?.closedTerminals).toEqual([]);
    expect(publications.at(-1)?.removedSessionIDs).toEqual([]);
  });

  it.each([
    ["connected", { state: "connected", can_launch: true, reason: "", checked_at: "2026-09-14T00:00:00Z", last_success_at: "2026-09-14T00:00:00Z" }],
    ["unverified", { state: "unavailable", can_launch: false, reason: "verification_stale", checked_at: "2026-09-14T00:00:00Z", last_success_at: "2026-09-14T00:00:00Z" }],
    ["recovering", { state: "checking", can_launch: false, reason: "owner_recovering", checked_at: null }],
  ])("delivers the limits of a %s Codex subscription, whose status has no credentials_saved", (_, codex) => {
    const now = Date.parse("2026-09-14T00:00:00Z");
    const windows = [{ duration_minutes: 10080, used_percent: 82, resets_at: "2026-09-15T00:00:00Z", measured_at: "2026-09-14T00:00:00Z" }];
    // The first answer comes from GET /integrations, which has the field; the stream then replaces it whole.
    let integrations = {
      gitlab: false, codex_connection: { ...codex, credentials_saved: true, subscription_limits: { plan: "pro", measured_at: "2026-09-14T00:00:00Z", windows } },
    } as unknown as IntegrationStatus;
    const coordinator = new WorkspaceCoordinator("owner", (projection) => {
      if (projection.integrations) integrations = observeIntegrations(integrations, projection.integrations);
    });
    activeCoordinators.push(coordinator);
    coordinator.start();
    const socket = FakeSocket.instances[0];
    socket.open();
    const snapshot = { epoch: "limits", snapshot_id: "initial", snapshot_boundary: 1 };
    socket.message({ ...snapshot, type: "snapshot.begin" });
    socket.message({
      ...snapshot, type: "snapshot.chunk", kind: "integrations",
      data: {
        gitlab: false, github: false, openai: false, voice_max_seconds: 900,
        codex_connection: { ...codex, instance_id: "runtime", generation: "generation", revision: 7, subscription_limits: { plan: "pro", measured_at: "2026-09-14T00:00:00Z", windows } },
        claude_connection: { state: "verified", reason: "", can_launch: true, revision: 1, checked_at: null, published: true, check_running: false, subscription_limits: { plan: "pro", measured_at: "2026-09-14T00:00:00Z", windows } },
      },
    });
    socket.message({ ...snapshot, type: "snapshot.end", cursor: "one" });
    expect(integrations.voice_max_seconds).toBe(900);
    expect(integrations.codex_connection.credentials_saved).toBeUndefined();
    expect(connectedLimits(integrations, now)).toMatchObject([{ kind: "codex", plan: "Pro", windows }, { kind: "claude", windows }]);
  });

  it.each(["degraded", "healthy"])("keeps a renewed Codex verification distinct from a %s workspace source", async (health) => {
    vi.useFakeTimers();
    let observedAt = 0;
    vi.spyOn(performance, "now").mockImplementation(() => observedAt);
    let integrations: IntegrationStatus = {
      gitlab: false,
      codex_connection: { state: "not_connected", can_launch: false },
    };
    const coordinator = new WorkspaceCoordinator("owner", (projection) => {
      if (projection.integrations) {
        integrations = observeIntegrations(integrations, projection.integrations);
      }
    });
    activeCoordinators.push(coordinator);
    coordinator.start();
    const socket = FakeSocket.instances[0];
    socket.open();
    const snapshot = { epoch: "connection", snapshot_id: "initial", snapshot_boundary: 1 };
    socket.message({
      ...snapshot, type: "snapshot.begin",
      data: { source_health: { integrations: "healthy" }, fresh_for_ms: { integrations: 100 } },
    });
    socket.message({
      ...snapshot,
      type: "snapshot.chunk",
      kind: "integrations",
      data: {
        gitlab: false,
        codex_connection: {
          state: "connected", can_launch: true, generation: "generation", instance_id: "runtime",
          revision: 7, runtime_revision: 2, credential_revision: 3, fresh_for_ms: 100,
        },
      },
    });
    socket.message({ ...snapshot, type: "snapshot.end", cursor: "one" });
    expect(selectCodexConnection(integrations.codex_connection).canLaunch).toBe(true);

    observedAt = 50;
    socket.message({
      type: "heartbeat", epoch: "connection", sequence: 1, cursor: "one",
      fresh_for_ms: { integrations: 200 },
    });
    observedAt = 150;
    expect(selectCodexConnection(integrations.codex_connection).canLaunch).toBe(true);
    expect(integrations.codex_connection.credential_revision).toBe(3);
    expect(integrations.codex_connection.client_fresh_until).toBe(250);

    socket.message({
      type: "resource.upsert", epoch: "connection", sequence: 2, cursor: "two",
      kind: "session", data: session,
    });
    if (health === "degraded") {
      socket.message({
        type: "source.health", epoch: "connection", sequence: 3, cursor: "three",
        kind: "integrations", data: { status: "degraded" }, fresh_for_ms: { integrations: 0 },
      });
      expect(selectCodexConnection(integrations.codex_connection).canLaunch).toBe(false);
      // Queue another delta, then let the heartbeat arrive before that frame.
      socket.message({
        type: "resource.upsert", epoch: "connection", sequence: 4, cursor: "four",
        kind: "session", data: { ...session, status: "deleting" },
      });
    } else {
      // The confirmed lifetime of the renewed verification reaches zero.
      observedAt = 250;
    }
    socket.message({
      type: "heartbeat", epoch: "connection",
      sequence: health === "degraded" ? 4 : 2, cursor: health === "degraded" ? "four" : "two",
      fresh_for_ms: { integrations: 0 },
    });
    const expected = {
      state: "unavailable", canLaunch: false, action: "check",
      reason: health === "degraded" ? "" : "verification_stale",
      message: health === "degraded"
        ? "The Codex connection could not be verified."
        : "The last Codex verification expired.",
    };
    expect(selectCodexConnection(integrations.codex_connection)).toMatchObject(expected);
    await vi.advanceTimersToNextFrame();
    expect(coordinator.current().sourceHealth.integrations).toBe(health);
    expect(selectCodexConnection(integrations.codex_connection)).toMatchObject(expected);
  });

  it.each([
    { label: "longer REST lifetime", restTTL: 100, workspaceTTL: 10, initialHealth: "healthy", restAllowsLaunch: true },
    { label: "shorter REST lifetime", restTTL: 10, workspaceTTL: 100, initialHealth: "healthy", restAllowsLaunch: true },
    { label: "REST refusal", restTTL: 100, workspaceTTL: 100, initialHealth: "healthy", restAllowsLaunch: false },
    { label: "unknown workspace health", restTTL: 100, workspaceTTL: 100, initialHealth: undefined, restAllowsLaunch: true },
  ])("applies workspace health while retaining a newer REST decision ($label)", async ({ restTTL, workspaceTTL, initialHealth, restAllowsLaunch }) => {
    vi.useFakeTimers();
    let observedAt = 0;
    vi.spyOn(performance, "now").mockImplementation(() => observedAt);
    const rest: IntegrationStatus = {
      gitlab: true,
      codex_connection: {
        state: restAllowsLaunch ? "connected" : "unavailable",
        reason: restAllowsLaunch ? "" : "owner_unavailable",
        can_launch: restAllowsLaunch,
        generation: "generation",
        instance_id: "runtime",
        revision: 11,
        credential_revision: 3,
        fresh_for_ms: restTTL,
      },
    };
    let integrations = observeIntegrations({
      gitlab: false,
      codex_connection: { state: "not_connected", can_launch: false },
    }, rest);
    const coordinator = new WorkspaceCoordinator("owner", ({ integrations: incoming }) => {
      if (incoming) integrations = observeIntegrations(integrations, incoming);
    });
    activeCoordinators.push(coordinator);
    coordinator.start();
    const socket = FakeSocket.instances[0];
    socket.open();
    const snapshot = { epoch: "connection", snapshot_id: "initial", snapshot_boundary: 1 };
    socket.message({
      ...snapshot, type: "snapshot.begin",
      data: {
        source_health: initialHealth ? { integrations: initialHealth } : {},
        fresh_for_ms: { integrations: workspaceTTL },
      },
    });
    socket.message({
      ...snapshot, type: "snapshot.chunk", kind: "integrations",
      data: {
        gitlab: false,
        codex_connection: {
          state: "connected", can_launch: true, generation: "generation", instance_id: "runtime",
          revision: 10, credential_revision: 2, fresh_for_ms: workspaceTTL,
        },
      },
    });
    socket.message({ ...snapshot, type: "snapshot.end", cursor: "one" });
    expect(integrations).toMatchObject(rest);

    observedAt = 20;
    const restExpired = restAllowsLaunch && restTTL <= observedAt;
    const confirmed = {
      canLaunch: restAllowsLaunch && !restExpired,
      reason: restExpired ? "verification_stale" : rest.codex_connection.reason,
    };
    expect(selectCodexConnection(integrations.codex_connection)).toMatchObject(confirmed);

    observedAt = 21;
    socket.message({
      type: "source.health", epoch: "connection", sequence: 2, cursor: "two",
      kind: "integrations", data: { status: "degraded" }, fresh_for_ms: { integrations: 0 },
    });
    const degraded = {
      canLaunch: false, state: "unavailable", reason: rest.codex_connection.reason,
      message: restAllowsLaunch
        ? "The Codex connection could not be verified."
        : "Pandbox could not get status from the Codex connection owner.",
    };
    expect(selectCodexConnection(integrations.codex_connection)).toMatchObject(degraded);

    observedAt = 22;
    socket.message({
      type: "source.health", epoch: "connection", sequence: 3, cursor: "three",
      kind: "integrations", data: { status: "healthy" }, fresh_for_ms: { integrations: workspaceTTL },
    });
    await vi.advanceTimersToNextFrame();
    expect(selectCodexConnection(integrations.codex_connection)).toMatchObject(confirmed);

    observedAt = 150;
    socket.message({
      type: "source.health", epoch: "connection", sequence: 4, cursor: "four",
      kind: "integrations", data: { status: "degraded" }, fresh_for_ms: { integrations: 0 },
    });
    expect(selectCodexConnection(integrations.codex_connection)).toMatchObject(degraded);
    expect(integrations.codex_connection).toMatchObject({
      ...rest.codex_connection, client_source_healthy: false,
    });
    expect(integrations.codex_connection.client_fresh_until).toBeUndefined();
  });

  it("requests a replacement snapshot from a legacy server and discards an interrupted draft", async () => {
    vi.useFakeTimers();
    const coordinator = new WorkspaceCoordinator("owner", () => {});
    activeCoordinators.push(coordinator);
    coordinator.start();
    const initial = FakeSocket.instances[0];
    initial.open();
    const common = { epoch: "legacy", snapshot_id: "initial", snapshot_boundary: 1 };
    initial.message({ ...common, type: "snapshot.begin" });
    initial.message({ ...common, type: "snapshot.chunk", kind: "session", data: session });
    initial.message({ ...common, type: "snapshot.end", sequence: 1, cursor: "one" });
    initial.close(1006);

    await vi.advanceTimersByTimeAsync(2000);
    const interrupted = FakeSocket.instances[1];
    interrupted.open();
    expect(JSON.parse(interrupted.sent[0])).toEqual({ type: "subscribe" });
    const replacement = { ...common, snapshot_id: "replacement", snapshot_boundary: 4, sequence: 4, cursor: "four" };
    interrupted.message({ ...replacement, type: "snapshot.begin" });
    interrupted.message({
      ...replacement, type: "snapshot.chunk", kind: "session",
      data: { ...session, status: "deleting" },
    });
    expect(coordinator.current().sessions[0].status).toBe(session.status);
    interrupted.close(1006);
    await vi.advanceTimersByTimeAsync(3000);

    const current = FakeSocket.instances[2];
    current.open();
    expect(JSON.parse(current.sent[0])).toEqual({ type: "subscribe" });
    current.message({ ...replacement, type: "snapshot.begin" });
    current.message({ ...replacement, type: "snapshot.chunk", kind: "session", data: session });
    interrupted.message({ ...replacement, type: "snapshot.end" });
    expect(coordinator.current().state).toBe("resynchronizing");
    expect(coordinator.current().snapshotGeneration).toBe(1);

    current.message({ ...replacement, type: "snapshot.end" });
    expect(coordinator.current().state).toBe("live");
    expect(coordinator.current().snapshotGeneration).toBe(2);
    current.message({
      type: "resource.upsert", epoch: "legacy", sequence: 5,
      kind: "terminal", data: terminal,
    });
    await vi.advanceTimersToNextFrame();
    expect(coordinator.current().terminals.sandbox).toHaveLength(1);
  });

  it("attributes received frame bytes to their type and allowlisted resource kind", () => {
    takeBrowserTraffic();
    const coordinator = new WorkspaceCoordinator("owner", () => {});
    activeCoordinators.push(coordinator);
    coordinator.start();
    const socket = FakeSocket.instances[0];
    socket.open();
    const common = { epoch: "bytes", snapshot_id: "s", snapshot_boundary: 1 };
    const frames = [
      { ...common, type: "snapshot.begin" },
      { ...common, type: "snapshot.chunk", kind: "session", data: session },
      {
        ...common,
        type: "snapshot.chunk",
        kind: "terminal_limit",
        id: "sandbox",
        data: 4,
      },
      { ...common, type: "snapshot.end", cursor: "one" },
      {
        type: "resource.upsert",
        epoch: "bytes",
        sequence: 2,
        cursor: "two",
        kind: "terminal",
        data: { ...terminal, title: "Hello ø 🙂" },
      },
    ];
    for (const frame of frames) socket.message(frame);
    const bytes = frames.map((frame) => utf8ByteLength(JSON.stringify(frame)));
    const snapshot = bytes[0] + bytes[1] + bytes[2] + bytes[3];
    const traffic = takeBrowserTraffic();
    expect(traffic.frames_kind_terminal_limit).toBeUndefined();
    expect(traffic).toMatchObject({
      frames_received: 5,
      bytes_received: snapshot + bytes[4],
      bytes_snapshot: snapshot,
      bytes_resource_upsert: bytes[4],
      frames_kind_session: 1,
      bytes_kind_session: bytes[1],
      frames_kind_terminal: 1,
      bytes_kind_terminal: bytes[4],
    });
    expect(bytes[4]).toBeGreaterThan(JSON.stringify(frames[4]).length);
  });

  it("fences an obsolete render callback after a replacement snapshot", () => {
    const callbacks: FrameRequestCallback[] = [];
    vi.stubGlobal("requestAnimationFrame", (callback: FrameRequestCallback) =>
      callbacks.push(callback),
    );
    vi.stubGlobal("cancelAnimationFrame", vi.fn());
    const coordinator = new WorkspaceCoordinator("owner", () => {});
    activeCoordinators.push(coordinator);
    coordinator.start();
    const initial = FakeSocket.instances[0];
    initial.open();
    const common = {
      epoch: "replay",
      snapshot_id: "initial",
      snapshot_boundary: 1,
    };
    initial.message({ ...common, type: "snapshot.begin" });
    initial.message({
      ...common,
      type: "snapshot.chunk",
      kind: "session",
      data: session,
    });
    initial.message({ ...common, type: "snapshot.end", cursor: "one" });
    initial.message({
      type: "source.health",
      epoch: "replay",
      sequence: 2,
      cursor: "two",
      kind: "runtime",
      data: { status: "degraded" },
    });
    setAccessPhase("recheck_required");
    setAccessPhase("ready");
    const resumed = FakeSocket.instances[1];
    resumed.open();
    const replacement = { ...common, snapshot_id: "replacement", snapshot_boundary: 2 };
    resumed.message({ ...replacement, type: "snapshot.begin", data: { source_health: { runtime: "degraded" } } });
    resumed.message({ ...replacement, type: "snapshot.chunk", kind: "session", data: session });
    resumed.message({ ...replacement, type: "snapshot.end", sequence: 2 });
    resumed.message({
      type: "resource.upsert",
      epoch: "replay",
      sequence: 3,
      cursor: "three",
      kind: "session",
      data: { ...session, status: "deleting" },
    });
    expect(callbacks).toHaveLength(2);
    callbacks[0](0);
    expect(coordinator.current().sessions[0].status).toBe(session.status);
    callbacks[1](0);
    expect(coordinator.current().state).toBe("live");
    expect(coordinator.current().sessions[0].status).toBe("deleting");
    expect(coordinator.current().sourceHealth.runtime).toBe("degraded");
  });

  it.each(["disconnect", "authentication"])(
    "retains an accepted update before a render frame across %s",
    async (transition) => {
      vi.useFakeTimers();
      vi.stubGlobal(
        "requestAnimationFrame",
        vi.fn(() => 1),
      );
      vi.stubGlobal("cancelAnimationFrame", vi.fn());
      const coordinator = new WorkspaceCoordinator("owner", () => {});
      activeCoordinators.push(coordinator);
      coordinator.start();
      const first = FakeSocket.instances[0];
      first.open();
      const common = {
        epoch: "retained",
        snapshot_id: "initial",
        snapshot_boundary: 1,
      };
      first.message({ ...common, type: "snapshot.begin" });
      first.message({
        ...common,
        type: "snapshot.chunk",
        kind: "session",
        data: session,
      });
      first.message({ ...common, type: "snapshot.end", cursor: "one" });
      first.message({
        type: "resource.upsert",
        epoch: "retained",
        sequence: 2,
        cursor: "two",
        kind: "session",
        data: { ...session, status: "deleting" },
      });
      if (transition === "authentication") {
        setAccessPhase("recheck_required");
        setAccessPhase("ready");
      } else {
        first.close(1006);
        await vi.advanceTimersByTimeAsync(2000);
      }
      const resumed = FakeSocket.instances[1];
      resumed.open();
      expect(JSON.parse(resumed.sent[0])).toEqual({ type: "subscribe" });
      expect(coordinator.current().sessions[0].status).toBe("deleting");
      resumed.message({
        type: "heartbeat",
        epoch: "retained",
        sequence: 2,
        cursor: "two",
      });
      expect(coordinator.current().state).not.toBe("live");
      expect(coordinator.current().sessions[0].status).toBe("deleting");
    },
  );

  it("requires a full snapshot after reconnect even when heartbeats already arrive", async () => {
    vi.useFakeTimers();
    const coordinator = new WorkspaceCoordinator("owner", () => {});
    activeCoordinators.push(coordinator);
    coordinator.start();
    const first = FakeSocket.instances[0];
    first.open();
    first.message({ type: "heartbeat" });
    expect(coordinator.current().state).not.toBe("live");
    first.message({
      type: "snapshot.begin",
      epoch: "quiet",
      snapshot_id: "s",
      snapshot_boundary: 0,
    });
    first.message({
      type: "snapshot.end",
      epoch: "quiet",
      snapshot_id: "s",
      snapshot_boundary: 0,
      cursor: "zero",
    });
    first.close(1006);
    await vi.advanceTimersByTimeAsync(2000);
    const resumed = FakeSocket.instances[1];
    resumed.open();
    resumed.message({ type: "heartbeat" });
    expect(coordinator.current().state).not.toBe("live");
    resumed.message({ type: "heartbeat", epoch: "quiet", cursor: "other" });
    expect(coordinator.current().state).not.toBe("live");
    resumed.message({ type: "heartbeat", epoch: "quiet", cursor: "zero" });
    expect(coordinator.current().state).toBe("connecting");
    const replacement = { epoch: "quiet", snapshot_id: "new", snapshot_boundary: 0 };
    resumed.message({ ...replacement, type: "snapshot.begin" });
    resumed.message({ ...replacement, type: "snapshot.end" });
    expect(coordinator.current().state).toBe("live");
  });

  it("streams profile revisions and removals and clears missing sources on a replacement snapshot", async () => {
    const values: WorkspaceProjection[] = [];
    const coordinator = new WorkspaceCoordinator("owner", (value) =>
      values.push(value),
    );
    activeCoordinators.push(coordinator);
    coordinator.start();
    const socket = FakeSocket.instances[0];
    socket.open();
    const profile = {
      id: "profile",
      name: "Current",
      revision: 2,
      status: "preparing",
      definition: { tools: [], services: [] },
    };
    const common = {
      epoch: "profiles",
      snapshot_id: "initial",
      snapshot_boundary: 0,
    };
    socket.message({
      ...common,
      type: "snapshot.begin",
      data: {
        source_health: { profiles: "healthy", preparation: "healthy" },
        source_observed_at: {
          profiles: new Date().toISOString(),
          preparation: new Date().toISOString(),
        },
      },
    });
    socket.message({
      ...common,
      type: "snapshot.chunk",
      kind: "environment_profile",
      data: profile,
    });
    socket.message({ ...common, type: "snapshot.end" });
    await new Promise<void>((resolve) =>
      requestAnimationFrame(() => resolve()),
    );
    expect(values.at(-1)?.environmentProfiles).toEqual([profile]);
    socket.message({
      type: "resource.upsert",
      kind: "environment_profile",
      sequence: 1,
      data: { ...profile, revision: 1, name: "Obsolete" },
    });
    await new Promise<void>((resolve) =>
      requestAnimationFrame(() => resolve()),
    );
    expect(values.at(-1)?.environmentProfiles?.[0].name).toBe("Current");
    socket.message({
      type: "resource.remove",
      kind: "environment_profile",
      id: profile.id,
      sequence: 2,
    });
    await new Promise<void>((resolve) =>
      requestAnimationFrame(() => resolve()),
    );
    expect(values.at(-1)?.environmentProfiles).toEqual([]);
    socket.message({
      ...common,
      snapshot_id: "replacement",
      snapshot_boundary: 2,
      type: "snapshot.begin",
    });
    socket.message({
      ...common,
      snapshot_id: "replacement",
      snapshot_boundary: 2,
      type: "snapshot.end",
    });
    await new Promise<void>((resolve) =>
      requestAnimationFrame(() => resolve()),
    );
    expect(values.at(-1)?.environmentProfiles).toBeUndefined();
    await new Promise<void>((resolve) =>
      requestAnimationFrame(() => resolve()),
    );
    expect(values.at(-1)?.preparation).toBeUndefined();
  });

  it("retires auth-blocked sockets and resumes once without accepting obsolete frames", () => {
    const values: WorkspaceProjection[] = [];
    const coordinator = new WorkspaceCoordinator("owner", (value) =>
      values.push(value),
    );
    coordinator.start();
    const old = FakeSocket.instances[0];
    old.open();
    setAccessPhase("recheck_required");
    setAccessPhase("verifying");
    expect(FakeSocket.instances).toHaveLength(1);
    expect(values.at(-1)?.state).toBe("auth_required");
    setAccessPhase("ready");
    setAccessPhase("ready");
    expect(FakeSocket.instances).toHaveLength(2);
    old.message({
      type: "snapshot.begin",
      epoch: "obsolete",
      snapshot_id: "old",
      snapshot_boundary: 1,
    });
    old.message({
      type: "snapshot.end",
      epoch: "obsolete",
      snapshot_id: "old",
      snapshot_boundary: 1,
    });
    expect(values.at(-1)?.state).toBe("resynchronizing");
    const resumed = FakeSocket.instances[1];
    resumed.open();
    resumed.message({
      type: "snapshot.begin",
      epoch: "current",
      snapshot_id: "new",
      snapshot_boundary: 2,
    });
    resumed.message({
      type: "snapshot.end",
      epoch: "current",
      snapshot_id: "new",
      snapshot_boundary: 2,
      cursor: "current:2",
    });
    expect(values.at(-1)?.state).toBe("live");
    coordinator.stop();
    setAccessPhase("recheck_required");
    setAccessPhase("ready");
    expect(FakeSocket.instances).toHaveLength(2);
  });

  it("continues bounded retries when MFA cancels an active backoff timer", async () => {
    vi.useFakeTimers();
    const coordinator = new WorkspaceCoordinator("owner", () => {});
    activeCoordinators.push(coordinator);
    coordinator.start();
    FakeSocket.instances[0].close(1006);
    setAccessPhase("recheck_required");
    setAccessPhase("ready");
    expect(FakeSocket.instances).toHaveLength(2);
    FakeSocket.instances[1].close(1006);
    await vi.advanceTimersByTimeAsync(3_000);
    expect(FakeSocket.instances).toHaveLength(3);
    coordinator.stop();
  });

  it.each(["mfa", "ready", "lost", "stopped"] as const)(
    "fences a pending 1008 session check after %s",
    async (mode) => {
      vi.useFakeTimers();
      let release!: (value: Response) => void;
      const pending = new Promise<Response>((resolve) => {
        release = resolve;
      });
      vi.stubGlobal(
        "fetch",
        vi.fn((path: string) =>
          path === "/api/v1/auth/me"
            ? pending
            : Promise.resolve(new Response(null, { status: 204 })),
        ),
      );
      const coordinator = new WorkspaceCoordinator("owner", () => {});
      activeCoordinators.push(coordinator);
      coordinator.start();
      FakeSocket.instances[0].close(1008);
      if (mode === "mfa") setAccessPhase("recheck_required");
      if (mode === "lost") invalidateIdentity();
      if (mode === "stopped") coordinator.stop();
      advanceAuthGeneration();
      if (mode !== "lost") confirmAccessReady();
      const expected = mode === "lost" || mode === "stopped" ? 1 : 2;
      expect(FakeSocket.instances).toHaveLength(expected);
      release(
        new Response(
          JSON.stringify({
            owner: { id: "owner" },
            auth: { credential_type: "browser", mfa_required: true },
          }),
        ),
      );
      await vi.advanceTimersByTimeAsync(0);
      expect(FakeSocket.instances).toHaveLength(expected);
      if (expected === 2) {
        FakeSocket.instances[1].close(1006);
        await vi.advanceTimersByTimeAsync(3_000);
        expect(FakeSocket.instances).toHaveLength(3);
      }
      coordinator.stop();
    },
  );

  it("keeps a healthy socket during same-owner ready renewal", () => {
    const coordinator = new WorkspaceCoordinator("owner", () => {});
    activeCoordinators.push(coordinator);
    coordinator.start();
    const socket = FakeSocket.instances[0];
    socket.open();
    advanceAuthGeneration();
    confirmAccessReady();
    expect(FakeSocket.instances).toHaveLength(1);
    expect(socket.readyState).toBe(1);
    coordinator.stop();
  });

  it("retires the owner when a policy check returns a different authenticated user", async () => {
    const lost = vi.fn();
    window.addEventListener("pandbox-session-lost", lost);
    vi.stubGlobal(
      "fetch",
      vi.fn((path: string) =>
        Promise.resolve(
          path === "/api/v1/auth/me"
            ? new Response(
                JSON.stringify({
                  owner: { id: "other" },
                  auth: { credential_type: "browser", mfa_required: false },
                }),
              )
            : new Response(null, { status: 204 }),
        ),
      ),
    );
    const coordinator = new WorkspaceCoordinator("owner", () => {});
    activeCoordinators.push(coordinator);
    try {
      coordinator.start();
      FakeSocket.instances[0].close(1008);
      await vi.waitFor(() => expect(lost).toHaveBeenCalledTimes(1));
      confirmAccessReady();
      expect(FakeSocket.instances).toHaveLength(1);
    } finally {
      coordinator.stop();
      window.removeEventListener("pandbox-session-lost", lost);
    }
  });

  it.each([false, true])('awaits authoritative policy-check completion (MFA required: %s)', async required => {
    const requireMFA = vi.fn();
    window.addEventListener('pandbox-auth-required', requireMFA);
    const fetch = vi.fn(async () => new Response(JSON.stringify({ owner: { id: 'owner' }, auth: { credential_type: 'browser', mfa_required: required } })));
    vi.stubGlobal('fetch', fetch);
    const coordinator = new WorkspaceCoordinator('owner', () => {});
    activeCoordinators.push(coordinator);
    try {
      coordinator.start();
      FakeSocket.instances[0].close(1008);
      await vi.waitFor(() => {
        if (required) expect(requireMFA).toHaveBeenCalledTimes(1);
        else expect(coordinator.current().state).toBe('backing_off');
      });
      expect(fetch).toHaveBeenCalledWith('/api/v1/auth/me', expect.anything());
      expect(requireMFA).toHaveBeenCalledTimes(required ? 1 : 0);
    } finally {
      coordinator.stop();
      window.removeEventListener('pandbox-auth-required', requireMFA);
    }
  });

  it("publishes a snapshot atomically and then applies ordered deltas", async () => {
    const values: WorkspaceProjection[] = [];
    const coordinator = new WorkspaceCoordinator("owner", (value) =>
      values.push(value),
    );
    coordinator.start();
    const socket = FakeSocket.instances[0];
    socket.open();
    await new Promise<void>((resolve) =>
      requestAnimationFrame(() => resolve()),
    );
    expect(JSON.parse(socket.sent[0])).toEqual({ type: "subscribe" });
    socket.message({
      type: "snapshot.begin",
      epoch: "epoch",
      sequence: 2,
      snapshot_id: "snapshot-one",
      snapshot_boundary: 2,
      cursor: "two",
    });
    socket.message({
      type: "snapshot.chunk",
      epoch: "epoch",
      sequence: 2,
      snapshot_id: "snapshot-one",
      snapshot_boundary: 2,
      kind: "session",
      id: "sandbox",
      data: session,
    });
    socket.message({
      type: "snapshot.chunk",
      epoch: "epoch",
      sequence: 2,
      snapshot_id: "snapshot-one",
      snapshot_boundary: 2,
      kind: "terminal",
      id: "tab",
      data: terminal,
    });
    socket.message({
      type: "snapshot.chunk",
      epoch: "epoch",
      sequence: 2,
      snapshot_id: "snapshot-one",
      snapshot_boundary: 2,
      kind: "pid_sample",
      id: "sandbox",
      data: {
        sandbox_id: "sandbox",
        container_id: "container",
        runtime_incarnation: "runtime",
        observed_at: "2026-09-15T12:00:00Z",
        pids_current: 146,
        pids_max: 512,
        pids_unlimited: false,
      },
    });
    socket.message({
      type: "snapshot.chunk",
      epoch: "epoch",
      sequence: 2,
      snapshot_id: "snapshot-one",
      snapshot_boundary: 2,
      kind: "integrations",
      id: "owner",
      data: {
        gitlab: true,
        codex_connection: {can_launch: true,
          state: "connected",
          generation: "auth-generation",
          fresh_until: "2026-09-15T12:02:00Z",
        },
      },
    });
    await new Promise<void>((resolve) =>
      requestAnimationFrame(() => resolve()),
    );
    expect(values.some((value) => value.sessions.length > 0)).toBe(false);
    socket.message({
      type: "snapshot.end",
      epoch: "epoch",
      sequence: 2,
      snapshot_id: "snapshot-one",
      snapshot_boundary: 2,
      cursor: "two",
    });
    await new Promise<void>((resolve) =>
      requestAnimationFrame(() => resolve()),
    );
    expect(values.at(-1)?.terminals.sandbox[0].title).toBe("Codex");
    await new Promise<void>((resolve) =>
      requestAnimationFrame(() => resolve()),
    );
    expect(values.at(-1)?.pidSamples.sandbox.pids_current).toBe(146);
    await new Promise<void>((resolve) =>
      requestAnimationFrame(() => resolve()),
    );
    expect(values.at(-1)?.integrations?.codex_connection?.state).toBe(
      "connected",
    );
    await new Promise<void>((resolve) =>
      requestAnimationFrame(() => resolve()),
    );
    expect(values.at(-1)?.snapshotGeneration).toBe(1);
    socket.message({
      type: "resource.upsert",
      epoch: "epoch",
      sequence: 3,
      cursor: "three",
      kind: "terminal",
      id: "tab",
      data: { ...terminal, title: "Renamed" },
    });
    await new Promise<void>((resolve) =>
      requestAnimationFrame(() => resolve()),
    );
    expect(values.at(-1)?.terminals.sandbox[0].title).toBe("Renamed");
    await new Promise<void>((resolve) =>
      requestAnimationFrame(() => resolve()),
    );
    expect(values.at(-1)?.snapshotGeneration).toBe(1);
    socket.message({
      type: "resource.upsert",
      epoch: "epoch",
      sequence: 4,
      cursor: "four",
      kind: "pid_sample",
      id: "sandbox",
      data: {
        sandbox_id: "sandbox",
        runtime_incarnation: "runtime",
        observed_at: "2026-09-15T12:00:05Z",
        pids_current: 150,
        pids_max: 512,
        pids_unlimited: false,
      },
    });
    await new Promise<void>((resolve) =>
      requestAnimationFrame(() => resolve()),
    );
    expect(values.at(-1)?.pidSamples.sandbox.pids_current).toBe(150);
    socket.message({
      type: "resource.remove",
      epoch: "epoch",
      sequence: 5,
      cursor: "five",
      kind: "terminal",
      id: "tab",
    });
    await new Promise<void>((resolve) =>
      requestAnimationFrame(() => resolve()),
    );
    expect(values.at(-1)?.terminals.sandbox).toEqual([]);
    await new Promise<void>((resolve) =>
      requestAnimationFrame(() => resolve()),
    );
    expect(Object.values(sessionStorage)).not.toContain("five");
    coordinator.stop();
  });

  it("rejects an out-of-order delta and ignores callbacks from the retired socket", () => {
    const values: WorkspaceProjection[] = [];
    const coordinator = new WorkspaceCoordinator("owner", (value) =>
      values.push(value),
    );
    coordinator.start();
    const first = FakeSocket.instances[0];
    first.open();
    first.message({
      type: "snapshot.begin",
      epoch: "epoch",
      sequence: 0,
      snapshot_id: "snapshot-two",
      snapshot_boundary: 0,
    });
    first.message({
      type: "snapshot.end",
      epoch: "epoch",
      sequence: 0,
      snapshot_id: "snapshot-two",
      snapshot_boundary: 0,
      cursor: "zero",
    });
    first.message({
      type: "resource.upsert",
      epoch: "epoch",
      sequence: 2,
      kind: "session",
      id: "sandbox",
      data: session,
    });
    expect(first.readyState).toBe(3);
    first.message({
      type: "resource.upsert",
      epoch: "epoch",
      sequence: 1,
      kind: "session",
      id: "sandbox",
      data: session,
    });
    expect(values.at(-1)?.sessions).toEqual([]);
    coordinator.stop();
  });

  it("rejects chunks from a different snapshot boundary", () => {
    const coordinator = new WorkspaceCoordinator("owner", () => {});
    coordinator.start();
    const socket = FakeSocket.instances[0];
    socket.open();
    socket.message({
      type: "snapshot.begin",
      epoch: "epoch",
      sequence: 4,
      snapshot_id: "current",
      snapshot_boundary: 4,
    });
    socket.message({
      type: "snapshot.chunk",
      epoch: "epoch",
      sequence: 4,
      snapshot_id: "stale",
      snapshot_boundary: 3,
      kind: "session",
      id: "sandbox",
      data: session,
    });
    expect(socket.readyState).toBe(3);
    coordinator.stop();
  });

  it("requests a full snapshot after reload instead of replaying onto empty state", () => {
    sessionStorage.setItem(
      `pandbox.workspace.cursor.${location.origin}.owner`,
      "cursor-from-retired-page",
    );
    const values: WorkspaceProjection[] = [];
    const coordinator = new WorkspaceCoordinator("owner", (value) =>
      values.push(value),
    );
    coordinator.start();
    const socket = FakeSocket.instances[0];
    socket.open();
    expect(JSON.parse(socket.sent[0])).toEqual({ type: "subscribe" });
    socket.message({
      type: "snapshot.begin",
      epoch: "fresh-epoch",
      sequence: 8,
      snapshot_id: "fresh-snapshot",
      snapshot_boundary: 8,
    });
    socket.message({
      type: "snapshot.chunk",
      epoch: "fresh-epoch",
      sequence: 8,
      snapshot_id: "fresh-snapshot",
      snapshot_boundary: 8,
      kind: "session",
      id: "sandbox",
      data: session,
    });
    socket.message({
      type: "snapshot.end",
      epoch: "fresh-epoch",
      sequence: 8,
      snapshot_id: "fresh-snapshot",
      snapshot_boundary: 8,
      cursor: "fresh-cursor",
    });
    expect(values.at(-1)?.sessions.map((value) => value.id)).toEqual([
      "sandbox",
    ]);
    coordinator.stop();
  });

  it("retires an open blackholed socket and reconnects", () => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date("2026-09-15T12:00:00Z"));
    vi.spyOn(Math, "random").mockReturnValue(0);
    const coordinator = new WorkspaceCoordinator("owner", () => {});
    coordinator.start();
    const first = FakeSocket.instances[0];
    first.open();
    first.message({
      type: "snapshot.begin",
      epoch: "epoch",
      sequence: 0,
      snapshot_id: "snapshot",
      snapshot_boundary: 0,
    });
    first.message({
      type: "snapshot.end",
      epoch: "epoch",
      sequence: 0,
      snapshot_id: "snapshot",
      snapshot_boundary: 0,
      cursor: "cursor",
    });
    vi.advanceTimersByTime(45_000);
    expect(first.readyState).toBe(3);
    vi.advanceTimersByTime(1_000);
    expect(FakeSocket.instances).toHaveLength(2);
    coordinator.stop();
    vi.useRealTimers();
  });

  it("times out when an upgraded socket never sends its first snapshot", () => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date("2026-09-15T12:02:00Z"));
    vi.spyOn(Math, "random").mockReturnValue(0);
    const coordinator = new WorkspaceCoordinator("owner", () => {});
    coordinator.start();
    const first = FakeSocket.instances[0];
    first.open();
    vi.advanceTimersByTime(15_000);
    expect(first.readyState).toBe(3);
    vi.advanceTimersByTime(1_000);
    expect(FakeSocket.instances).toHaveLength(2);
    coordinator.stop();
    vi.useRealTimers();
  });
});
