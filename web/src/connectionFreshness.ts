export function effectiveConnectionState<Status extends {
  state: string;
  client_fresh_until?: number;
  client_source_healthy?: boolean;
  fresh_for_ms?: number;
  client_observed_at?: number;
}>(
  status: Status,
  elapsedNow = performance.now(),
): Status["state"] | "unavailable" {
  if (status.state !== "connected") return status.state;
  if (status.client_source_healthy === false) return "unavailable";
  if (status.client_fresh_until !== undefined)
    return elapsedNow < status.client_fresh_until ? "connected" : "unavailable";
  if (
    status.fresh_for_ms === undefined ||
    status.client_observed_at === undefined ||
    elapsedNow - status.client_observed_at >= status.fresh_for_ms
  )
    return "unavailable";
  return status.state;
}
