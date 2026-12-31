import { enablePerformance, hasPerformance, takePerformance } from "./browserPerformance";
import { takeBrowserTraffic, sentHTTPRequest } from "./trafficStats";
import { safeFields } from "./connectionDiagnosticPolicy";
import {
  admit,
  appendFeedOpens,
  appendPerformance,
  assembleBatch,
  feedOpenSlots,
} from "./diagnosticBatch";
import type { Diagnostic, FeedOpenSample } from "./diagnosticBatch";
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
let queue: readonly Diagnostic[] = [];
let active = false;
let dropped = 0;
let diagnosticGeneration = 0;
let flushTimer = 0;
let lastFlush = performance.now();
// Feed opening samples wait outside the event queue and only fill the room a
// batch leaves. The last answer from Manager (auth/me) turns them on or off;
// a new diagnostics context keeps that answer but drops what was collected.
const noFeedOpens = () => ({
  enabled: false,
  samples: [] as FeedOpenSample[],
  completed: 0,
  dropped: 0,
});
let feedOpens = noFeedOpens();
let performanceDropped = 0;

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
      metadata.conversation_id,
      metadata.history_pages,
      metadata.history_posts,
      metadata.history_before,
      metadata.history_floor,
      metadata.history_older,
      metadata.history_fills,
      metadata.history_button,
      metadata.history_first_continuation,
      metadata.history_reason,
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
    if (!browserID) browserID = crypto.randomUUID();
    const item = {
      event,
      browser_id: browserID,
      ...metadata,
      ...safeFields({
        previous_state: previous?.state,
        previous_reason_code: previous?.reason,
      }),
    };
    const admitted = admit(queue, item);
    queue = admitted.queue;
    if (admitted.outcome === "displaced" || admitted.outcome === "refused")
      dropped++;
    if (admitted.outcome === "added" || admitted.outcome === "displaced")
      scheduleFlush();
  } catch {
    /* Diagnostics cannot change the caller's outcome. */
  }
}
export function enableFeedOpens(enabled: boolean) {
  enablePerformance(enabled);
  if (enabled) {
    feedOpens.enabled = true;
    scheduleFlush();
  } else {
    feedOpens = noFeedOpens();
    performanceDropped = 0;
  }
}
// The context a measurement starts in, or undefined while it is off.
export const feedOpenEpoch = () =>
  feedOpens.enabled ? diagnosticGeneration : undefined;
export function reportFeedOpen(sample: FeedOpenSample, epoch: number) {
  if (!feedOpens.enabled || epoch !== diagnosticGeneration) return;
  feedOpens.completed++;
  if (feedOpens.samples.length < feedOpenSlots) feedOpens.samples.push(sample);
  else feedOpens.dropped++;
  scheduleFlush();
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
async function drain(leaving = false) {
  if (active) return;
  if (!leaving && performance.now() - lastFlush < 60000) {
    if (queue.length || feedOpens.enabled) scheduleFlush();
    return;
  }
  if (!browserID) browserID = crypto.randomUUID();
  const batch = appendFeedOpens(
    assembleBatch(queue, dropped, takeBrowserTraffic(), browserID),
    feedOpens.samples,
    feedOpens.completed,
    feedOpens.dropped,
  );
  const { events } = batch;
  if (feedOpens.enabled) {
    const metrics = takePerformance();
    metrics.dropped += performanceDropped;
    performanceDropped = appendPerformance(events, metrics);
  }
  feedOpens.samples = feedOpens.samples.slice(batch.sent);
  if (batch.counted) feedOpens.completed = feedOpens.dropped = 0;
  queue = [];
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
      keepalive: leaving || document.visibilityState === "hidden",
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

if (typeof window !== "undefined")
  window.addEventListener("pagehide", () => {
    if (feedOpens.enabled && (hasPerformance() || feedOpens.samples.length || performanceDropped))
      void drain(true);
  });

// Clear telemetry from the previous authenticated context without touching auth.
export function clearConnectionDiagnostics() {
  lastReceived = undefined;
  context = {};
  recent.clear();
  queue = [];
  dropped = 0;
  diagnosticGeneration++;
  browserID = "";
  feedOpens = { ...noFeedOpens(), enabled: feedOpens.enabled };
  enablePerformance(false);
  enablePerformance(feedOpens.enabled);
  performanceDropped = 0;
  takeBrowserTraffic();
  window.clearTimeout(flushTimer);
  flushTimer = 0;
  lastFlush = performance.now();
}
