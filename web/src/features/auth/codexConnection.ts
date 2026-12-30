import { effectiveConnectionState as effectiveCodexState } from "../../connectionFreshness";
export { effectiveConnectionState as effectiveCodexState } from "../../connectionFreshness";
import {
  connectionConfirmation,
  connectionDiagnosticContext,
  diagnoseConnection,
} from "../../connectionDiagnostics";
import { useEffect, useState } from "react";
import type { CodexConnectionStatus, IntegrationStatus } from "../../api";

export function observeIntegrations(
  previous: IntegrationStatus,
  next: IntegrationStatus,
  observedAt = performance.now(),
): IntegrationStatus {
  const prior = previous.codex_connection;
  const current = next.codex_connection;
  if (
    prior.generation &&
    prior.generation === current.generation &&
    prior.revision !== undefined &&
    current.revision !== undefined &&
    current.revision < prior.revision
  ) {
    if (current.client_source_healthy === undefined) return previous;
    // The source can change health while the newer verification keeps its own deadline.
    return {
      ...previous,
      codex_connection: {
        ...prior,
        client_source_healthy: current.client_source_healthy,
      },
    };
  }
  const sameConfirmation =
    prior.generation === current.generation &&
    prior.instance_id === current.instance_id &&
    prior.state === current.state &&
    prior.checked_at === current.checked_at &&
    (prior.runtime_revision ?? prior.revision) ===
      (current.runtime_revision ?? current.revision) &&
    prior.credential_revision === current.credential_revision;
  diagnoseConnection("integration_applied", {
    ...connectionConfirmation(current),
    outcome: sameConfirmation ? "same_confirmation" : "new_confirmation",
    elapsed_ms:
      prior.client_observed_at === undefined
        ? 0
        : Math.max(0, observedAt - prior.client_observed_at),
  });
  const observed: IntegrationStatus = {
    ...next,
    codex_connection: {
      ...current,
      fresh_for_ms: sameConfirmation
        ? prior.fresh_for_ms
        : current.fresh_for_ms,
      client_observed_at: sameConfirmation
        ? prior.client_observed_at
        : observedAt,
    },
  };
  connectionDiagnosticContext(
    connectionConfirmation(observed.codex_connection),
  );
  return observed;
}

/** Whether an accepted login is saved, whatever its state now. The workspace stream leaves the explicit field out. */
export function codexCredentialsSaved(codex: CodexConnectionStatus) {
  return codex.credentials_saved ?? (codex.state === "connected" || Boolean(codex.last_success_at));
}

export type CodexConnectionAction =
  | "connect"
  | "reconnect"
  | "resume"
  | "check"
  | null;

function unavailableMessage(reason: string | undefined): string {
  switch (reason) {
    case "owner_unavailable":
      return "Pandbox could not get status from the Codex connection owner.";
    case "owner_missing":
      return "The Codex connection owner is stopped or missing.";
    case "owner_generation_mismatch":
      return "The Codex connection owner reported a different connection.";
    case "owner_status_unsupported":
      return "The Codex connection owner does not support status checks.";
    case "owner_status_invalid":
      return "The Codex connection owner returned an invalid status.";
    case "owner_runtime_incompatible":
      return "The Codex connection owner uses an incompatible runtime.";
    case "verification_stale":
      return "The last Codex verification expired.";
    case "provider_rate_limited":
      return "Codex is limiting verification requests.";
    case "verification_unavailable":
      return "The Codex connection owner could not verify credentials with Codex.";
    case "refresh_unconfirmed":
      return "Codex could not confirm the credential refresh.";
    case "access_expired":
      return "Codex could not confirm that the access credential will stay valid long enough.";
    case "verification_timeout":
      return "Codex verification timed out.";
    case "projection_publication_timeout":
      return "The verified Codex credentials could not be published in time.";
    case "owner_instance_superseded":
      return "A newer Codex connection owner took over credential publication.";
    case "owner_stopped":
      return "The Codex connection owner stopped.";
    case "connection_metadata_invalid":
      return "Pandbox could not read the saved Codex connection.";
    case "disconnecting":
      return "The Codex connection is being disconnected.";
    default:
      return "The Codex connection could not be verified.";
  }
}

export function selectCodexConnection(
  status: CodexConnectionStatus,
  elapsedNow = performance.now(),
) {
  return selectEffectiveCodexConnection(status, effectiveCodexState(status, elapsedNow), elapsedNow);
}

function selectEffectiveCodexConnection(
  status: CodexConnectionStatus,
  state: CodexConnectionStatus["state"],
  elapsedNow = performance.now(),
) {
  const ownerVerificationExpired =
    status.client_fresh_until !== undefined
      ? status.client_source_healthy === true &&
        (status.fresh_until !== undefined || status.fresh_for_ms !== undefined) &&
        elapsedNow >= status.client_fresh_until
      : status.client_source_healthy !== false &&
        status.fresh_for_ms !== undefined &&
        status.client_observed_at !== undefined &&
        elapsedNow - status.client_observed_at >= status.fresh_for_ms;
  const reason =
    status.state === "connected" && state === "unavailable" && ownerVerificationExpired
      ? "verification_stale"
      : status.reason ?? "";
  if (reason === "owner_recovering")
    return {
      state,
      reason,
      canLaunch: false,
      message: "Restoring Codex connection",
      action: null as CodexConnectionAction,
    };
  if (reason === "owner_recovery_blocked")
    return {
      state,
      reason,
      canLaunch: false,
      message: `Codex recovery blocked${status.recovery_reason ? ` (${status.recovery_reason})` : ""}.`,
      action: "check" as CodexConnectionAction,
    };
  if (state === "connected")
    return {
      state,
      reason,
      canLaunch: status.can_launch === true,
      message: "Codex is connected.",
      action: null as CodexConnectionAction,
    };
  if (state === "not_connected")
    return {
      state,
      reason,
      canLaunch: false,
      message: "Connect Codex before starting a Codex tab.",
      action: "connect" as CodexConnectionAction,
    };
  if (state === "reconnect_required" || reason === "migration_required")
    return {
      state: "reconnect_required",
      reason,
      canLaunch: false,
      message:
        reason === "migration_required"
          ? "Reconnect Codex to upgrade the saved connection."
          : "Sign in to Codex to continue.",
      action: "reconnect" as CodexConnectionAction,
    };
  if (state === "checking")
    return {
      state,
      reason,
      canLaunch: false,
      message: "Checking the Codex connection…",
      action: "resume" as CodexConnectionAction,
    };
  return {
    state: "unavailable",
    reason,
    canLaunch: false,
    message: unavailableMessage(reason),
    action: "check" as CodexConnectionAction,
  };
}

export function useCodexConnection(status: CodexConnectionStatus) {
  const { state, elapsedNow } = useCodexConnectionState(status);
  return selectEffectiveCodexConnection(status, state, elapsedNow);
}

export function useEffectiveCodexState(status: CodexConnectionStatus) {
  return useCodexConnectionState(status).state;
}

function useCodexConnectionState(status: CodexConnectionStatus) {
  const [, setTick] = useState(0);
  useEffect(() => {
    const timer = window.setInterval(() => setTick((tick) => tick + 1), 1_000);
    return () => window.clearInterval(timer);
  }, []);
  const elapsedNow = performance.now();
  const state = effectiveCodexState(status, elapsedNow);
  useEffect(() => {
    diagnoseConnection(
      state === "unavailable" && status.state === "connected"
        ? "connection_expired"
        : "connection_effective",
      {
        ...connectionConfirmation(status),
        state,
        elapsed_ms:
          status.client_observed_at === undefined
            ? 0
            : Math.max(0, elapsedNow - status.client_observed_at),
      },
    );
  }, [state, status, elapsedNow]);
  return { state, elapsedNow };
}
