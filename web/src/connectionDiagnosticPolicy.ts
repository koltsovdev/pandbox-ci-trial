import type { CodexConnectionStatus } from "./api";

export type ConnectionObservation = {
  auth_transition_id?: number;
  auth_generation?: number;
  auth_challenge_id?: number;
  auth_decision?: string;
  last_received_runtime_revision?: number;
  last_received_connection_revision?: number;
  last_received_credential_revision?: number;
  last_received_fresh_for_ms?: number;
  last_received_age_ms?: number;
  last_received_generation?: string;
  last_received_source?: string;
  stream_id?: string;
  http_request_id?: string;
  operation_id?: string;
  cancellation_reason?: string;
  acceptance_source?: string;
  state?: string;
  server_state?: string;
  reason_code?: string;
  connection_generation?: string;
 runtime_incarnation?: string;
 recovery_reason?: string;
  runtime_auth_revision?: number;
  persisted_connection_revision?: number;
  credential_revision?: number;
  workspace_sequence?: number;
  dropped_count?: number;
  previous_state?: string;
  previous_reason_code?: string;
  fresh_for_ms?: number;
  elapsed_ms?: number;
  checked_at?: string;
  last_success_at?: string;
  fresh_until?: string;
  access_expires_at?: string;
  outcome?: string;
  endpoint_category?: string;
  http_status?: number;
  error_code?: string;
  workspace_state?: string;
  visibility?: string;
  source_health?: string;
  last_observed_at?: string;
  blocked_reason?: string;
  frame_type?: string;
  cursor?: string;
  profile_id?: string;
  sandbox_id?: string;
  conversation_id?: string;
  history_pages?: number;
  history_posts?: number;
  history_before?: number;
  history_floor?: number;
  history_older?: boolean;
  history_fills?: boolean;
  history_button?: boolean;
  history_first_continuation?: boolean;
  history_reason?: HistoryReason;
};
// Why the feed shows or hides "Load earlier messages". The server and the
// OpenAPI contract accept the same values.
export const historyReasons = ["no_older", "away_from_top", "retry", "stalled", "batch_limit", "auto_load"] as const;
export type HistoryReason = typeof historyReasons[number];
export type Event =
  | "history_settled"
  | "auth_transition"
  | "workspace_received"
  | "workspace_applied"
  | "workspace_state"
  | "workspace_disconnect"
  | "workspace_resync"
  | "integration_applied"
  | "integration_ignored"
  | "connection_effective"
  | "connection_expired"
  | "connection_check"
  | "action_request"
  | "action_result"
  | "creation_accepted"
  | "action_blocked"
  | "diagnostics_dropped";
const reasonCodes = new Set([
 "owner_recovering", "owner_recovery_blocked",
  "credential_invalid",
  "refresh_unconfirmed",
  "refresh_rejected",
  "access_expired",
  "account_changed",
  "owner_stopped",
  "projection_publication_timeout",
  "verification_timeout",
  "",
  "owner_unavailable",
  "verification_stale",
  "owner_generation_mismatch",
  "owner_status_unsupported",
  "owner_status_invalid",
  "owner_runtime_incompatible",
  "owner_missing",
  "connection_metadata_invalid",
  "migration_required",
  "disconnecting",
  "preparing_sign_in_environment",
  "owner_starting",
  "installing_codex",
  "waiting_for_sign_in",
  "login_finalization_pending",
  "owner_check_pending",
  "authorization_required_after_update",
  "authorization_rejected",
  "provider_rate_limited",
  "verification_unavailable",
  "awaiting_login",
  "awaiting_verification",
  "verification_pending",
  "status_unavailable",
  "not_connected",
]);
const states = new Set([
  "connected",
  "checking",
  "unavailable",
  "reconnect_required",
  "not_connected",
]);
const outcomes = new Set([
  "clicked",
  "completed",
  "failed",
  "sent",
  "blocked",
  "disabled",
  "enabled",
  "applied",
  "ignored",
  "same_confirmation",
  "new_confirmation",
  "transport_error",
  "canceled",
  "accepted",
  "timeout",
  "stopped",
  "dropped",
]);
const endpoints = new Set([
  "integration_status",
  "profile_save",
  "profile_preparation",
  "sandbox_creation",
  "codex_launch",
  "terminal_launch",
]);
const errorCodes = new Set([
  "codex_connection_required",
  "codex_connection_unavailable",
  "profile_revision_conflict",
  "environment_preparing",
  "environment_failed",
  "dependency_unavailable",
  "unauthorized",
  "origin_forbidden",
  "login_in_progress",
  "profile_not_found",
  "invalid_profile",
  "temporarily_unavailable",
  "not_found",
]);
const hex = /^[a-f0-9-]{16,64}$/;
const resource =
  /^(default|[a-z]+-[a-f0-9]{16,64}|[a-f0-9]{24,64}|[a-f0-9-]{36})$/;
export function connectionConfirmation(
  status: CodexConnectionStatus | undefined | null,
): ConnectionObservation {
  if (!status || typeof status !== "object") return {};
  return {
    server_state: status.state,
    reason_code: status.reason,
    connection_generation: status.generation,
 runtime_incarnation:status.instance_id,
 recovery_reason:status.recovery_reason,
    runtime_auth_revision: status.runtime_revision,
    persisted_connection_revision: status.revision,
    credential_revision: status.credential_revision,
    fresh_for_ms: status.fresh_for_ms,
    checked_at: status.checked_at,
    last_success_at: status.last_success_at,
    fresh_until: status.fresh_until,
    access_expires_at: status.access_expires_at,
  };
}
export function safeFields(input: ConnectionObservation): ConnectionObservation {
  const result: Record<string, unknown> = {};
  // Feed history counts are exact: a browser sends only a non-negative safe
  // integer, unrounded, and leaves out anything else.
  for (const key of [
    "history_pages", "history_posts", "history_before", "history_floor",
  ] as const) {
    const n = input[key];
    if (Number.isSafeInteger(n) && (n as number) >= 0) result[key] = n;
  }
  for (const key of [
    "auth_transition_id",
    "auth_generation",
    "auth_challenge_id",
    "last_received_runtime_revision",
    "last_received_connection_revision",
    "last_received_credential_revision",
    "last_received_fresh_for_ms",
    "last_received_age_ms",
    "runtime_auth_revision",
    "persisted_connection_revision",
    "credential_revision",
    "workspace_sequence",
    "dropped_count",
    "fresh_for_ms",
    "elapsed_ms",
    "http_status",
  ] as const) {
    const n = input[key];
    if (
      typeof n === "number" &&
      Number.isFinite(n) &&
      Math.abs(n) <= Number.MAX_SAFE_INTEGER
    )
      result[key] = Math.round(n);
  }
  for (const key of [
    "last_received_generation",
    "stream_id",
    "http_request_id",
    "connection_generation",
 "runtime_incarnation",
  ] as const) {
    const v = input[key];
    if (v && hex.test(v)) result[key] = v;
  }
  for (const key of ["history_older", "history_fills", "history_button", "history_first_continuation"] as const) {
    if (typeof input[key] === "boolean") result[key] = input[key];
  }
  if (input.history_reason && (historyReasons as readonly string[]).includes(input.history_reason))
    result.history_reason = input.history_reason;
  for (const key of ["profile_id", "sandbox_id", "conversation_id"] as const) {
    const v = input[key];
    if (v && resource.test(v)) result[key] = v;
  }
  if (input.operation_id && /^(?:initial-)?[a-f0-9-]{16,64}$/.test(input.operation_id))
    result.operation_id = input.operation_id;
  for (const key of [
    "checked_at",
    "last_success_at",
    "fresh_until",
    "access_expires_at",
    "last_observed_at",
  ] as const) {
    const v = input[key];
    if (v && v.length <= 40 && Number.isFinite(Date.parse(v)))
      result[key] = new Date(v).toISOString();
  }
  for (const [key, values] of [
    ["auth_decision", new Set(["started", "deferred", "superseded", "rotated", "settled", "session_lost", "unavailable", "canceled", "requirement_observed", "challenge_started", "bootstrapping", "ready", "recheck_required", "verifying", "signed_out", "access_resumed", "read_resumed", "transport_resumed", "stale_suppressed", "verification_confirmed", "verification_rejected", "read_recovered"])],
    ["last_received_source", new Set(["rest", "workspace"])],
    ["cancellation_reason", new Set(["workspace_accepted", "submission_disposed", "request_timeout", "request_aborted", "abort_unconfirmed"])],
    ["acceptance_source", new Set(["http", "workspace"])],
    ["recovery_reason",new Set(["owner_identity_unconfirmed","private_home_adoption_failed","private_home_unavailable","private_home_identity_mismatch","predecessor_stop_unconfirmed","candidate_preparation_failed","private_credentials_missing"])],
 ["previous_state", states],
    ["previous_reason_code", reasonCodes],
    ["source_health", new Set(["healthy", "degraded"])],
    [
      "blocked_reason",
      new Set([
        "codex_unavailable",
        "profile_not_ready",
        "repository_invalid",
        "profile_missing",
        "tool_missing",
        "submitting",
        "form_invalid",
        "profile_name_missing",
        "component_version_missing",
        "none",
        "stale_transport",
        "sequence_gap",
        "epoch_mismatch",
        "resync_requested",
        "confirmation_ignored_workspace",
      ]),
    ],
    ["state", states],
    ["server_state", states],
    ["reason_code", reasonCodes],
    ["outcome", outcomes],
    ["endpoint_category", endpoints],
    ["error_code", errorCodes],
    [
      "workspace_state",
      new Set([
        "connecting",
        "live",
        "backing_off",
        "resynchronizing",
        "offline",
        "auth_required",
      ]),
    ],
    ["visibility", new Set(["visible", "hidden"])],
    [
      "frame_type",
      new Set([
        "snapshot.begin",
        "snapshot.chunk",
        "snapshot.end",
        "resource.upsert",
        "source.health",
        "resync_required",
        "heartbeat",
      ]),
    ],
  ] as const) {
    const value = input[key];
    if (value !== undefined)
      result[key] = values.has(value) ? value : "unrecognized";
  }
  if (input.cursor && /^[A-Za-z0-9_-]{1,192}$/.test(input.cursor))
    result.cursor = input.cursor;
  return result;
}
