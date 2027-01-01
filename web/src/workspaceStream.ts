import { streamDisconnected } from "./browserPerformance";
import {
  receivedWorkspaceFrame,
  browserTraffic,
  utf8ByteLength,
} from "./trafficStats";
import { api } from "./api";
import {
  accessSnapshot,
  subscribeAccess,
  diagnoseAuth,
  currentAuthGeneration,
  authContextIsCurrent,
  currentIdentity,
} from "./features/auth/authContext";
import {
  readCurrentSession,
  isSessionLost,
  publishSessionLost,
} from "./features/auth/sessionCheck";
import {
  connectionConfirmation,
  connectionDiagnosticContext,
  diagnoseConnection,
} from "./connectionDiagnostics";
import { mergeSessionProjection } from "./sessionProjection";
import { acceptProfileStream } from "./features/new-sandbox/profileSource";
import { preparationIsOlder } from "./features/new-sandbox/profileOrdering";
import type { StatisticsRange, StatisticsUpdate } from "./features/statistics/types";
import type {
  EnvironmentProfile,
  PreparationQueue,
  IntegrationStatus,
  PIDSample,
  Session,
  TerminalResource,
} from "./api";

export type WorkspaceConnectionState =
  | "connecting"
  | "live"
  | "backing_off"
  | "resynchronizing"
  | "offline"
  | "auth_required";
export type WorkspaceProjection = {
  state: WorkspaceConnectionState;
  sessions: Session[];
  terminals: Record<string, TerminalResource[]>;
  terminalLimits: Record<string, number>;
  terminalCursors: Record<string, string>;
  pidSamples: Record<string, PIDSample>;
  conversationListVersions: Record<string, number>;
  integrations?: IntegrationStatus;
  environmentProfiles?: EnvironmentProfile[];
  preparation?: PreparationQueue;
  sourceHealth: Record<string, string>;
  sourceObservedAt: Record<string, string>;
  sourceFreshUntil: Record<string, number>;
  revision: number;
  snapshotGeneration: number;
  removedSessionIDs?: string[];
  removedTerminalIDs?: string[];
  closedTerminals?: Pick<TerminalResource, "id" | "session_id">[];
};

type StreamMessage = {
  type: string;
  epoch?: string;
  sequence?: number;
  cursor?: string;
  snapshot_id?: string;
  snapshot_boundary?: number;
  kind?: string;
  id?: string;
  data?: unknown;
  reason?: string;
  diagnostic_stream_id?: string;
  fresh_for_ms?: Record<string, number>;
  server_time?: string;
  capabilities?: { statistics?: boolean };
  request_id?: number;
  storage?: StatisticsUpdate["storage"];
};
type SnapshotDraft = {
  sessions: Session[];
  terminals: Record<string, TerminalResource[]>;
  terminalLimits: Record<string, number>;
  terminalCursors: Record<string, string>;
  pidSamples: Record<string, PIDSample>;
  conversationListVersions: Record<string, number>;
  integrations?: IntegrationStatus;
  environmentProfiles?: EnvironmentProfile[];
  preparation?: PreparationQueue;
  sourceHealth: Record<string, string>;
  sourceObservedAt: Record<string, string>;
  sourceFreshUntil: Record<string, number>;
  removedSessionIDs: string[];
  removedTerminalIDs: string[];
  closedTerminals: Pick<TerminalResource, "id" | "session_id">[];
};

const emptyDraft = (): SnapshotDraft => ({
  sessions: [],
  terminals: {},
  terminalLimits: {},
  terminalCursors: {},
  pidSamples: {},
  conversationListVersions: {},
  integrations: undefined,
  environmentProfiles: undefined,
  preparation: undefined,
  sourceHealth: {},
  sourceObservedAt: {},
  sourceFreshUntil: {},
  removedSessionIDs: [],
  removedTerminalIDs: [],
  closedTerminals: [],
});

const automaticAttempts: number[] = [];
export function automaticNetworkDelay(now = Date.now(), permits = 1) {
  // A wall-clock rollback (including deterministic fake clocks) starts a new
  // accounting window. Keeping future timestamps would block reconnects for
  // an unbounded period.
  if (automaticAttempts.length && now < automaticAttempts[0])
    automaticAttempts.length = 0;
  while (automaticAttempts.length && now - automaticAttempts[0] >= 60_000)
    automaticAttempts.shift();
  if (automaticAttempts.length + permits > 6)
    return Math.max(1_000, 60_000 - (now - automaticAttempts[0]));
  for (let index = 0; index < permits; index++) automaticAttempts.push(now);
  return 0;
}

export function resetAutomaticNetworkBudgetForTests() {
  automaticAttempts.length = 0;
}

export class WorkspaceCoordinator {
  private socket: WebSocket | null = null;
  private statisticsTransport?: WebSocket;
  private statistics?: {
    range: StatisticsRange;
    sandbox?: string;
    receive(update: StatisticsUpdate): void;
  };
  private statisticsRequestID = 0;
  private unsubscribeAccess?: () => void;
  private authSuspended = false;
  private accessResume = accessSnapshot().resume;
  private identity = currentIdentity();
  private timer = 0;
  private handshakeTimer = 0;
  private livenessTimer = 0;
  private lastInboundAt = 0;
  private generation = 0;
  private attempts: number[] = [];
  private reconnectAttempt = 0;
  private stopped = false;
  private epoch = "";
  private sequence = 0;
  private draft: SnapshotDraft | null = null;
  private snapshotID = "";
  private snapshotBoundary = 0;
  private pendingDraft: SnapshotDraft | null = null;
  private renderFrame = 0;
  private projection: WorkspaceProjection = {
    state: "connecting",
    ...emptyDraft(),
    revision: 0,
    snapshotGeneration: 0,
  };

  constructor(
    private ownerID: string,
    private publish: (value: WorkspaceProjection) => void,
    private refreshOwnerView?: (revision?: number) => void,
    private refreshSessionGroups?: (revision?: number) => void,
  ) {}

  start() {
    this.stopped = false;
    document.addEventListener("visibilitychange", this.onVisibilityChange);
    this.unsubscribeAccess = subscribeAccess(this.onAccess);
    this.onAccess();
    if (!this.authSuspended) this.connect("connecting");
  }
  stop() {
    this.unsubscribeAccess?.();
    this.stopped = true;
    this.pendingDraft = null;
    if (this.renderFrame) cancelAnimationFrame(this.renderFrame);
    this.renderFrame = 0;
    this.generation++;
    window.clearTimeout(this.timer);
    window.clearTimeout(this.handshakeTimer);
    window.clearTimeout(this.livenessTimer);
    this.timer = 0;
    this.handshakeTimer = 0;
    this.livenessTimer = 0;
    document.removeEventListener("visibilitychange", this.onVisibilityChange);
    this.socket?.close(1000, "workspace unmounted");
    this.socket = null;
    acceptProfileStream({ live: false });
  }
  current() {
    return this.projection;
  }

  subscribeStatistics(range: StatisticsRange, sandbox: string | undefined, receive: (update: StatisticsUpdate) => void) {
    const subscription = { range, sandbox, receive };
    this.statistics = subscription;
    this.sendStatisticsSubscription();
    return () => {
      if (this.statistics !== subscription) return;
      this.statistics = undefined;
      const socket = this.socket;
      if (socket && socket === this.statisticsTransport && socket.readyState === WebSocket.OPEN) {
        socket.send(JSON.stringify({ type: "statistics.unsubscribe" }));
      }
    };
  }

  private sendStatisticsSubscription() {
    const socket = this.socket;
    if (!this.statistics || !socket || socket !== this.statisticsTransport || socket.readyState !== WebSocket.OPEN) return;
    const { range, sandbox } = this.statistics;
    socket.send(JSON.stringify({ type: "statistics.subscribe", range, sandbox, request_id: ++this.statisticsRequestID }));
  }

  private flushPending(state: WorkspaceConnectionState) {
    if (this.renderFrame) cancelAnimationFrame(this.renderFrame);
    this.renderFrame = 0;
    const pending = this.pendingDraft;
    this.pendingDraft = null;
    if (pending) this.commitNow(pending, false, state);
  }

  private setState(state: WorkspaceConnectionState) {
    this.flushPending(state);
    diagnoseConnection("workspace_state", { workspace_state: state });
    if (this.projection.state === state) return;
    this.projection = {
      ...this.projection,
      state,
      revision: this.projection.revision + 1,
      removedSessionIDs: [],
      removedTerminalIDs: [],
      closedTerminals: [],
    };
    this.publishProfiles();
    connectionDiagnosticContext({
      workspace_state: this.projection.state,
      workspace_sequence: this.sequence,
      source_health: this.projection.sourceHealth.integrations,
      last_observed_at: this.projection.sourceObservedAt.integrations,
    });
    diagnoseConnection("workspace_applied", {
      ...(this.projection.integrations
        ? connectionConfirmation(this.projection.integrations.codex_connection)
        : {}),
      outcome: "applied",
    });
    this.publish(this.projection);
  }
  private commit(next: SnapshotDraft, fullSnapshot = false) {
    if (!fullSnapshot && typeof requestAnimationFrame === "function") {
      this.pendingDraft = next;
      if (!this.renderFrame) {
        const socket = this.socket,
          generation = this.generation;
        this.renderFrame = requestAnimationFrame(() => {
          if (!socket || !this.owns(socket, generation)) return;
          this.renderFrame = 0;
          const pending = this.pendingDraft;
          this.pendingDraft = null;
          if (pending) this.commitNow(pending);
        });
      }
      return;
    }
    this.pendingDraft = null;
    this.commitNow(next, fullSnapshot);
  }
  private commitNow(
    next: SnapshotDraft,
    fullSnapshot = false,
    state: WorkspaceConnectionState = "live",
  ) {
    this.applyFreshness(next);
    const knownSessions = new Map(
      this.projection.sessions.map((item) => [item.id, item]),
    );
    next.sessions = next.sessions.map((item) =>
      mergeSessionProjection(knownSessions.get(item.id), item),
    );
    this.projection = {
      ...this.projection,
      ...next,
      state,
      revision: this.projection.revision + 1,
      snapshotGeneration:
        this.projection.snapshotGeneration + (fullSnapshot ? 1 : 0),
      removedSessionIDs: [...next.removedSessionIDs],
      removedTerminalIDs: [...next.removedTerminalIDs],
      closedTerminals: [...next.closedTerminals],
    };
    this.publishProfiles();
    this.publish(this.projection);
    // Removals describe one committed delta, not durable tombstones.
    next.removedSessionIDs = [];
    next.removedTerminalIDs = [];
    next.closedTerminals = [];
  }

  private publishProfiles() {
    acceptProfileStream({
      live: this.projection.state === "live",
      profiles: this.projection.environmentProfiles,
      preparation: this.projection.preparation,
      profilesObservedAt: this.projection.sourceObservedAt.profiles,
      profilesHealthy:
        this.projection.sourceHealth.profiles === undefined
          ? undefined
          : this.projection.sourceHealth.profiles === "healthy",
      preparationHealthy:
        this.projection.sourceHealth.preparation === undefined
          ? undefined
          : this.projection.sourceHealth.preparation === "healthy",
      preparationFreshForMS:
        this.projection.sourceFreshUntil.preparation === undefined
          ? undefined
          : Math.max(
              0,
              this.projection.sourceFreshUntil.preparation - performance.now(),
            ),
    });
  }

  private connect(state: WorkspaceConnectionState) {
    if (
      this.stopped ||
      this.socket ||
      currentIdentity() !== this.identity ||
      accessSnapshot().phase !== "ready"
    )
      return;
    const now = Date.now();
    this.attempts = this.attempts.filter((value) => now - value < 60_000);
    const sharedDelay = automaticNetworkDelay(now);
    if (this.attempts.length >= 6 || sharedDelay) {
      this.setState("offline");
      this.schedule(Math.max(sharedDelay, 30_000));
      return;
    }
    this.attempts.push(now);
    browserTraffic("reconnects");
    this.setState(state);
    this.epoch = "";
    this.sequence = 0;
    this.draft = null;
    const generation = ++this.generation;
    const protocol = location.protocol === "https:" ? "wss:" : "ws:";
    const socket = new WebSocket(
      `${protocol}//${location.host}/v1/workspace/stream`,
      "pandbox.workspace.v1",
    );
    this.socket = socket;
    this.handshakeTimer = window.setTimeout(() => {
      if (
        this.owns(socket, generation) &&
        socket.readyState === WebSocket.CONNECTING
      )
        socket.close();
    }, 10_000);
    socket.addEventListener("open", () => {
      if (!this.owns(socket, generation)) return;
      window.clearTimeout(this.handshakeTimer);
      this.handshakeTimer = 0;
      socket.send(JSON.stringify({ type: "subscribe" }));
      this.armLiveness(socket, generation, 15_000);
    });
    socket.addEventListener("message", (event) => {
      if (!this.owns(socket, generation) || typeof event.data !== "string") {
        diagnoseConnection("workspace_received", {
          outcome: "ignored",
          blocked_reason: "stale_transport",
        });
        return;
      }
      this.lastInboundAt = Date.now();
      this.armLiveness(socket, generation, 45_000);
      let message: StreamMessage;
      try {
        message = JSON.parse(event.data);
        receivedWorkspaceFrame(
          message.type,
          message.kind,
          utf8ByteLength(event.data),
        );
      } catch {
        this.resync(socket);
        return;
      }
      connectionDiagnosticContext({
        stream_id: message.diagnostic_stream_id,
        workspace_sequence: message.sequence,
        cursor: message.cursor,
      });
      if (
        message.kind === "integrations" ||
        message.type === "snapshot.begin" ||
        message.type === "snapshot.end"
      )
        diagnoseConnection("workspace_received", {
          frame_type: message.type,
          ...(message.kind === "integrations"
            ? connectionConfirmation(
                (message.data as IntegrationStatus | undefined)
                  ?.codex_connection,
              )
            : {}),
        });
      this.receive(message, socket);
    });
    socket.addEventListener("close", (event) => {
      diagnoseConnection("workspace_disconnect", {
        outcome: "transport_error",
        http_status: event.code,
      });
      if (!this.owns(socket, generation)) return;
      window.clearTimeout(this.handshakeTimer);
      window.clearTimeout(this.livenessTimer);
      this.handshakeTimer = 0;
      this.livenessTimer = 0;
      this.socket = null;
      if (this.stopped) return;
      streamDisconnected("workspace");
      if (event.code === 1008) {
        this.setState("auth_required");
        void this.confirmAccess(generation);
        return;
      }
      this.schedule();
    });
    socket.addEventListener("error", () => {
      if (this.owns(socket, generation)) socket.close();
    });
  }

  private onAccess = () => {
    if (this.stopped) return;
    if (currentIdentity() !== this.identity) {
      this.stop();
      return;
    }
    const access = accessSnapshot();
    const suspended = access.phase !== "ready";
    const renewed = access.resume !== this.accessResume;
    this.accessResume = access.resume;
    if (suspended === this.authSuspended && !renewed) return;
    this.authSuspended = suspended;
    if (!suspended) {
      // A ready-to-ready renewal can supersede an in-flight policy-close
      // session check. Recover its disconnected owner, preserving live sockets.
      if (!this.socket) {
        this.generation++;
        window.clearTimeout(this.timer);
        this.timer = 0;
        diagnoseAuth("transport_resumed");
        this.connect("resynchronizing");
      }
      return;
    }
    this.generation++;
    window.clearTimeout(this.timer);
    window.clearTimeout(this.handshakeTimer);
    window.clearTimeout(this.livenessTimer);
    this.timer = 0;
    this.handshakeTimer = 0;
    this.livenessTimer = 0;
    this.draft = null;
    const socket = this.socket;
    this.socket = null;
    socket?.close(1000, "authentication suspended");
    this.setState("auth_required");
  };

  private async confirmAccess(generation: number) {
    const authGeneration = currentAuthGeneration();
    const current = () =>
      !this.stopped &&
      this.generation === generation &&
      authContextIsCurrent(authGeneration);
    try {
      const session = await readCurrentSession(api.me, current);
      if (session.owner.id !== this.ownerID) {
        this.stop();
        publishSessionLost();
        return;
      }
      if (session.auth.mfa_required)
        window.dispatchEvent(new CustomEvent("pandbox-auth-required"));
      else if (current()) this.schedule();
    } catch (reason) {
      if (!current()) return;
      if (isSessionLost(reason)) publishSessionLost();
      else this.schedule();
    }
  }

  private owns(socket: WebSocket, generation: number) {
    return (
      !this.stopped && this.socket === socket && this.generation === generation
    );
  }

  private armLiveness(socket: WebSocket, generation: number, delay: number) {
    window.clearTimeout(this.livenessTimer);
    this.livenessTimer = window.setTimeout(() => {
      if (!this.owns(socket, generation)) return;
      this.retireSilentTransport(socket, generation);
    }, delay);
  }

  private retireSilentTransport(socket: WebSocket, generation: number) {
    if (!this.owns(socket, generation)) return;
    this.generation++;
    this.socket = null;
    window.clearTimeout(this.handshakeTimer);
    window.clearTimeout(this.livenessTimer);
    this.handshakeTimer = 0;
    this.livenessTimer = 0;
    this.setState("resynchronizing");
    socket.close();
    this.schedule();
  }

  private onVisibilityChange = () => {
    diagnoseConnection("workspace_state", {
      workspace_state: this.projection.state,
    });
    if (this.stopped || document.visibilityState !== "visible" || !this.socket)
      return;
    if (this.lastInboundAt && Date.now() - this.lastInboundAt >= 45_000)
      this.retireSilentTransport(this.socket, this.generation);
  };

  private receive(message: StreamMessage, socket: WebSocket) {
    if (!message.type) {
      this.resync(socket);
      return;
    }
    if (message.type === "statistics.snapshot" || message.type === "statistics.error") {
      if (socket === this.statisticsTransport && message.request_id === this.statisticsRequestID) {
        this.statistics?.receive({
          data: message.data as StatisticsUpdate["data"], storage: message.storage,
          readFailed: message.type === "statistics.error",
        });
      }
      return;
    }
    if (
      message.epoch &&
      this.epoch &&
      message.epoch !== this.epoch &&
      message.type !== "snapshot.begin"
    ) {
      this.resync(socket, "epoch_mismatch");
      return;
    }
    if (message.type === "snapshot.begin") {
      if (!message.snapshot_id || message.snapshot_boundary === undefined) {
        this.resync(socket);
        return;
      }
      this.epoch = message.epoch ?? "";
      this.sequence = message.snapshot_boundary;
      this.snapshotID = message.snapshot_id;
      this.snapshotBoundary = message.snapshot_boundary;
      this.pendingDraft = null;
      this.draft = emptyDraft();
      const health = (
        message.data as
          | {
              source_health?: Record<string, string>;
              source_observed_at?: Record<string, string>;
            }
          | undefined
      )?.source_health;
      if (health) this.draft.sourceHealth = health;
      if (health?.profiles === "healthy") this.draft.environmentProfiles = [];
      const observedAt = (
        message.data as
          | { source_observed_at?: Record<string, string> }
          | undefined
      )?.source_observed_at;
      if (observedAt) this.draft.sourceObservedAt = observedAt;
      const metadata = message.data as
        | { fresh_for_ms?: Record<string, number>; server_time?: string }
        | undefined;
      this.applyFreshness(this.draft, metadata?.fresh_for_ms);
      if (metadata?.server_time)
        this.draft.sourceObservedAt.profiles = metadata.server_time;
      this.setState("resynchronizing");
      return;
    }
    if (message.type === "snapshot.chunk") {
      if (
        !this.draft ||
        message.snapshot_id !== this.snapshotID ||
        message.snapshot_boundary !== this.snapshotBoundary ||
        !this.apply(this.draft, message, true)
      )
        this.resync(socket);
      return;
    }
    if (message.type === "snapshot.end") {
      if (
        !this.draft ||
        message.snapshot_id !== this.snapshotID ||
        message.snapshot_boundary !== this.snapshotBoundary
      ) {
        this.resync(socket);
        return;
      }
      const next = this.draft;
      this.draft = null;
      this.snapshotID = "";
      this.reconnectAttempt = 0;
      this.commit(next, true);
      // A save can land between the initial settings read and subscription.
      this.refreshOwnerView?.();
      this.refreshSessionGroups?.();
      return;
    }
    if (message.type === "heartbeat") {
      if (message.capabilities?.statistics === true && socket !== this.statisticsTransport) {
        this.statisticsTransport = socket;
        this.sendStatisticsSubscription();
      }
      if (message.fresh_for_ms) {
        const next = {
          ...this.projection,
          sourceFreshUntil: { ...this.projection.sourceFreshUntil },
          removedSessionIDs: [],
          removedTerminalIDs: [],
          closedTerminals: [],
        };
        this.applyFreshness(next, message.fresh_for_ms);
        if (this.pendingDraft)
          this.applyFreshness(this.pendingDraft, message.fresh_for_ms);
        this.projection = next;
        this.publishProfiles();
        this.publish(this.projection);
      }
      return;
    }
    if (message.type === "resync_required") {
      this.resync(socket);
      return;
    }
    if (!this.epoch || this.draft) {
      this.resync(socket);
      return;
    }
    if (
      message.sequence !== undefined &&
      message.sequence !== this.sequence + 1
    ) {
      this.resync(socket, "sequence_gap");
      return;
    }
    const next: SnapshotDraft = this.pendingDraft ?? {
      sessions: [...this.projection.sessions],
      terminals: Object.fromEntries(
        Object.entries(this.projection.terminals).map(([id, tabs]) => [
          id,
          [...tabs],
        ]),
      ),
      terminalLimits: { ...this.projection.terminalLimits },
      terminalCursors: { ...this.projection.terminalCursors },
      pidSamples: { ...(this.projection.pidSamples ?? {}) },
      conversationListVersions: this.projection.conversationListVersions,
      integrations: this.projection.integrations,
      environmentProfiles: this.projection.environmentProfiles,
      preparation: this.projection.preparation,
      sourceHealth: { ...this.projection.sourceHealth },
      sourceObservedAt: { ...this.projection.sourceObservedAt },
      sourceFreshUntil: { ...this.projection.sourceFreshUntil },
      removedSessionIDs: [],
      removedTerminalIDs: [],
      closedTerminals: [],
    };
    if (message.type === "resource.upsert") {
      if (!this.apply(next, message, false)) {
        this.resync(socket);
        return;
      }
    } else if (message.type === "resource.remove") this.remove(next, message);
    else if (message.type === "source.health") {
      const source = message.kind ?? "projection";
      const data = message.data as
        | { status?: string; observed_at?: string }
        | undefined;
      next.sourceHealth[source] = data?.status ?? "degraded";
      if (data?.observed_at) next.sourceObservedAt[source] = data.observed_at;
    } else {
      this.resync(socket);
      return;
    }
    this.applyFreshness(next, message.fresh_for_ms);
    if (message.server_time && message.kind === "environment_profile")
      next.sourceObservedAt.profiles = message.server_time;
    if (message.sequence !== undefined) this.sequence = message.sequence;
    if (
      message.type === "source.health" &&
      message.kind === "integrations" &&
      next.sourceHealth.integrations === "degraded"
    ) {
      // Revoke launch immediately, including when a draft is waiting to render.
      this.pendingDraft = next;
      this.flushPending("live");
    } else {
      this.commit(next);
    }
  }

  private applyFreshness(
    target: Pick<
      SnapshotDraft,
      "sourceFreshUntil" | "sourceHealth" | "integrations"
    >,
    values: Record<string, number> = {},
  ) {
    const now = performance.now();
    for (const [source, remaining] of Object.entries(values)) {
      if (Number.isFinite(remaining) && remaining >= 0)
        target.sourceFreshUntil[source] = now + remaining;
    }
    const health = target.sourceHealth.integrations;
    const sourceHealthy = health === "degraded" ? false : health === "healthy" ? true : undefined;
    if (health === "degraded") target.sourceFreshUntil.integrations = now;
    const deadline = target.sourceFreshUntil.integrations;
    if (target.integrations && (deadline !== undefined || sourceHealthy !== undefined)) {
      target.integrations = {
        ...target.integrations,
        codex_connection: {
          ...target.integrations.codex_connection,
          client_fresh_until: deadline,
          client_source_healthy: sourceHealthy,
        },
      };
    }
  }

  private apply(
    target: SnapshotDraft,
    message: StreamMessage,
    snapshot: boolean,
  ) {
    if (message.kind === "environment_profile") {
      const value = message.data as EnvironmentProfile;
      if (!value?.id || !value.definition || !Number.isInteger(value.revision))
        return false;
      const list = [...(target.environmentProfiles ?? [])];
      const index = list.findIndex((profile) => profile.id === value.id);
      if (index < 0) list.push(value);
      else if (!preparationIsOlder(value, list[index])) list[index] = value;
      target.environmentProfiles = list;
      return true;
    }
    if (message.kind === "preparation") {
      const value = message.data as PreparationQueue;
      if (!value || !Number.isInteger(value.configured_revision)) return false;
      const previous = target.preparation;
      if (
        !previous ||
        value.configured_revision >= previous.configured_revision
      )
        target.preparation = value;
      return true;
    }
    if (message.kind === "owner_view" || message.kind === "session_groups") {
      const revision = (message.data as { revision?: number } | undefined)?.revision;
      if (snapshot || message.id !== "owner" || !Number.isSafeInteger(message.sequence) ||
        revision === undefined || !Number.isSafeInteger(revision) || revision < 1) return false;
      if (message.kind === "session_groups") this.refreshSessionGroups?.(revision);
      else this.refreshOwnerView?.(revision);
      return true;
    }
    if (message.kind === "conversation_list") {
      if (snapshot || !message.id || !Number.isSafeInteger(message.sequence)) return false;
      target.conversationListVersions = { ...target.conversationListVersions, [message.id]: message.sequence! };
      return true;
    }
    if (message.kind === "session") {
      const value = message.data as Session;
      if (!value?.id) return false;
      const index = target.sessions.findIndex((item) => item.id === value.id);
      if (index < 0) target.sessions.push(value);
      else
        target.sessions[index] = mergeSessionProjection(
          target.sessions[index],
          value,
        );
      return true;
    }
    if (message.kind === "terminal") {
      const value = message.data as TerminalResource;
      if (!value?.id || !value.session_id) return false;
      if (value.closed_at) target.closedTerminals.push({ id: value.id, session_id: value.session_id });
      const list = target.terminals[value.session_id] ?? [];
      const index = list.findIndex((item) => item.id === value.id);
      if (index < 0) list.push(value);
      else list[index] = value;
      target.terminals[value.session_id] = list.filter(
        (item) => !item.closed_at,
      );
      return true;
    }
    if (
      message.kind === "terminal_limit" &&
      message.id &&
      typeof message.data === "number"
    ) {
      target.terminalLimits[message.id] = message.data;
      return true;
    }
    if (
      message.kind === "terminal_cursor" &&
      message.id &&
      typeof message.data === "string"
    ) {
      target.terminalCursors[message.id] = message.data;
      return true;
    }
    if (message.kind === "pid_sample" && message.id) {
      const value = message.data as PIDSample;
      if (
        !value?.sandbox_id ||
        value.sandbox_id !== message.id ||
        typeof value.pids_current !== "number"
      )
        return false;
      const previous = target.pidSamples[message.id];
      if (
        !previous ||
        !value.observed_at ||
        !previous.observed_at ||
        Date.parse(value.observed_at) >= Date.parse(previous.observed_at)
      )
        target.pidSamples[message.id] = value;
      return true;
    }
    if (message.kind === "integrations") {
      const value = message.data as IntegrationStatus;
      if (
        !value ||
        typeof value.gitlab !== "boolean" ||
        !value.codex_connection?.state
      )
        return false;
      // V1 before GitHub omits the field.
      target.integrations = { ...value, github: value.github === true };
      return true;
    }
    return snapshot ? false : false;
  }

  private remove(target: SnapshotDraft, message: StreamMessage) {
    if (message.kind === "environment_profile")
      target.environmentProfiles = (target.environmentProfiles ?? []).filter(
        (profile) => profile.id !== message.id,
      );
    if (message.kind === "session") {
      target.sessions = target.sessions.filter(
        (item) => item.id !== message.id,
      );
      if (message.id) {
        target.removedSessionIDs.push(message.id);
        delete target.terminals[message.id];
        delete target.terminalLimits[message.id];
        delete target.terminalCursors[message.id];
        delete target.pidSamples[message.id];
        if (message.id in target.conversationListVersions) {
          target.conversationListVersions = { ...target.conversationListVersions };
          delete target.conversationListVersions[message.id];
        }
      }
    }
    if (message.kind === "terminal") {
      for (const sessionID of Object.keys(target.terminals))
        target.terminals[sessionID] = target.terminals[sessionID].filter(
          (item) => item.id !== message.id,
        );
      if (message.id) target.removedTerminalIDs.push(message.id);
    }
    if (message.kind === "terminal_limit" && message.id)
      delete target.terminalLimits[message.id];
    if (message.kind === "terminal_cursor" && message.id)
      delete target.terminalCursors[message.id];
    if (message.kind === "pid_sample" && message.id)
      delete target.pidSamples[message.id];
  }

  private resync(socket: WebSocket, reason = "resync_requested") {
    browserTraffic("resyncs");
    diagnoseConnection("workspace_resync", {
      workspace_state: this.projection.state,
      blocked_reason: reason,
    });
    this.epoch = "";
    this.sequence = 0;
    this.draft = null;
    this.setState("resynchronizing");
    socket.close(1000, "workspace resync");
  }
  private schedule(explicit?: number) {
    if (this.stopped || this.timer || accessSnapshot().phase !== "ready")
      return;
    const base =
      explicit ??
      Math.min(30_000, 1_000 * 2 ** Math.min(this.reconnectAttempt++, 5));
    const jitter = Math.floor(base * 0.2 * Math.random());
    this.setState(navigator.onLine ? "backing_off" : "offline");
    this.timer = window.setTimeout(() => {
      this.timer = 0;
      this.connect("connecting");
    }, base + jitter);
  }
}
