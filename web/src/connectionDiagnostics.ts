import { takeBrowserTraffic, sentHTTPRequest } from "./trafficStats";
import { safeFields } from "./connectionDiagnosticPolicy";
import type {
  ConnectionObservation,
  Event,
} from "./connectionDiagnosticPolicy";
export { connectionConfirmation } from "./connectionDiagnosticPolicy";
export type { ConnectionObservation } from "./connectionDiagnosticPolicy";

let lastReceived: { fields: ConnectionObservation; at: number } | undefined;
let browserID = "";
let context: ConnectionObservation = {};
const recent = new Map<
  string,
  { signature: string; at: number; state?: string; reason?: string }
>();
const queue: Record<string, unknown>[] = [];
let active = false;
let dropped = 0;
let diagnosticGeneration = 0;
let flushTimer = 0;
let lastFlush = performance.now();
const encoder = new TextEncoder();

export function connectionDiagnosticContext(fields: ConnectionObservation) {
  context = { ...context, ...safeFields(fields) };
}
// Bounded, single-flight, best effort. No auth/API wrapper, business callback,
// durable backlog, automatic retry, or dependency on remote receipt.
export function diagnoseConnection(
  event: Event,
  fields: ConnectionObservation = {},
) {
  try {
    const now = performance.now();

    if (
      (event === "workspace_received" && fields.server_state) ||
      (["integration_ignored", "integration_applied"].includes(event) &&
        fields.endpoint_category === "integration_status")
    ) {
      lastReceived = {
        fields: {
          last_received_runtime_revision: fields.runtime_auth_revision,
          last_received_connection_revision:
            fields.persisted_connection_revision,
          last_received_credential_revision: fields.credential_revision,
          last_received_fresh_for_ms: fields.fresh_for_ms,
          last_received_generation: fields.connection_generation,
          last_received_source:
            event === "workspace_received" ? "workspace" : "rest",
        },
        at: now,
      };
    }
    const metadata = {
      ...context,
      ...safeFields(
        lastReceived
          ? {
              ...lastReceived.fields,
              last_received_age_ms: now - lastReceived.at,
            }
          : {},
      ),
      ...safeFields(fields),
      visibility: document.visibilityState,
    };
    const signature = JSON.stringify([
      metadata.auth_transition_id,
      metadata.auth_generation,
      metadata.auth_challenge_id,
      metadata.auth_decision,
      metadata.state,
      metadata.server_state,
      metadata.reason_code,
      metadata.workspace_state,
      metadata.outcome,
      metadata.connection_generation,
      metadata.runtime_incarnation,
      metadata.recovery_reason,
      metadata.endpoint_category,
      metadata.credential_revision,
      metadata.visibility,
      metadata.blocked_reason,
      metadata.operation_id,
      metadata.sandbox_id,
      metadata.acceptance_source,
      metadata.cancellation_reason,
    ]);
    const key = event + ":" + (metadata.endpoint_category ?? "");
    const previous = recent.get(key);
    if (
      !["action_request", "action_result", "connection_check"].includes(
        event,
      ) &&
      previous?.signature === signature &&
      now - previous.at < 30_000
    )
      return;
    if (recent.size >= 128) recent.delete(recent.keys().next().value!);
    recent.set(key, {
      signature,
      at: now,
      state: metadata.state ?? metadata.server_state,
      reason: metadata.reason_code,
    });
    if (queue.length >= 19) {
      const critical = new Set([
        "auth_transition",
        "action_request",
        "action_result",
        "creation_accepted",
        "connection_check",
        "integration_ignored",
      ]);
      const disposable = queue.findIndex(
        (item) => !critical.has(String(item.event)),
      );
      dropped++;
      if (!critical.has(event) || disposable < 0) return;
      queue.splice(disposable, 1);
    }
    if (!browserID) browserID = crypto.randomUUID();
    queue.push({
      event,
      browser_id: browserID,
      ...metadata,
      ...safeFields({
        previous_state: previous?.state,
        previous_reason_code: previous?.reason,
      }),
    });
    scheduleFlush();
  } catch {
    /* Diagnostics cannot change the caller's outcome. */
  }
}
function scheduleFlush() {
  if (flushTimer) return;
  flushTimer = window.setTimeout(
    () => {
      flushTimer = 0;
      void drain();
    },
    Math.max(0, 60000 - (performance.now() - lastFlush)),
  );
}
async function drain() {
  if (active || performance.now() - lastFlush < 60000) {
    if (queue.length) scheduleFlush();
    return;
  }
  if (!browserID) browserID = crypto.randomUUID();
  const events: Record<string, unknown>[] = [];
  while (queue.length) {
    const item = queue.shift()!;
    if (
      encoder.encode(JSON.stringify({ events: [...events, item] }))
        .byteLength <= 15500
    )
      events.push(item);
    else dropped++;
  }
  const traffic = takeBrowserTraffic();
  events.push({
    event: "browser_traffic_stats",
    browser_id: browserID,
    traffic: {
      ...traffic,
      diagnostics_sent: events.length,
      diagnostics_dropped: dropped,
    },
  });
  dropped = 0;
  lastFlush = performance.now();
  active = true;
  const authEpoch = diagnosticGeneration;
  try {
    sentHTTPRequest("/api/v1/diagnostics/codex-connection");
    const response = await fetch("/api/v1/diagnostics/codex-connection", {
      method: "POST",
      credentials: "same-origin",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ events }),
      keepalive: document.visibilityState === "hidden",
      signal: AbortSignal.timeout(1500),
    });
    if (!response.ok && authEpoch === diagnosticGeneration) {
      if (response.status === 401 || response.status === 403)
        clearConnectionDiagnostics();
      else dropped += events.length;
    }
  } catch {
    if (authEpoch === diagnosticGeneration) dropped += events.length;
  } finally {
    active = false;
    if (authEpoch === diagnosticGeneration) scheduleFlush();
  }
}
if (typeof document !== "undefined")
  document.addEventListener("visibilitychange", () => {
    if (
      document.visibilityState === "hidden" &&
      performance.now() - lastFlush >= 60000
    )
      void drain();
  });

// Clear telemetry from the previous authenticated context without touching auth.
export function clearConnectionDiagnostics() {
  lastReceived = undefined;
  context = {};
  recent.clear();
  queue.length = 0;
  dropped = 0;
  diagnosticGeneration++;
  browserID = "";
  takeBrowserTraffic();
  window.clearTimeout(flushTimer);
  flushTimer = 0;
  lastFlush = performance.now();
}
