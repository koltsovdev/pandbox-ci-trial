const totals: Record<string, number> = {};
// Count the UTF-8 bytes without allocating another copy of the response/frame.
export function utf8ByteLength(text: string): number {
  let bytes = 0;
  for (let i = 0; i < text.length; i++) {
    const code = text.charCodeAt(i);
    if (code < 0x80) bytes++;
    else if (code < 0x800) bytes += 2;
    else if (
      code >= 0xd800 &&
      code <= 0xdbff &&
      text.charCodeAt(i + 1) >= 0xdc00 &&
      text.charCodeAt(i + 1) <= 0xdfff
    ) {
      bytes += 4;
      i++;
    } else bytes += 3;
  }
  return bytes;
}
let observed = typeof performance === "undefined" ? 0 : performance.now();
let visible =
  typeof document === "undefined" || document.visibilityState !== "hidden";

function add(name: string, count = 1) {
  totals[name] = (totals[name] ?? 0) + count;
}
// Frame types and resource kinds are a fixed allowlist shared with the
// server's workspace_stream_stats; IDs and payload fields are never labels.
const frameTypes = [
  "statistics.snapshot",
  "statistics.error",
  "resource.upsert",
  "resource.remove",
  "source.health",
  "heartbeat",
];
const resourceKinds = [
  "session",
  "terminal",
  "environment_profile",
  "preparation",
  "pid_sample",
  "integrations",
];
export function receivedWorkspaceFrame(
  type: string,
  kind: string | undefined,
  bytes: number,
) {
  add("frames_received");
  add("bytes_received", bytes);
  const frameType = frameTypes.includes(type)
    ? type.replaceAll(".", "_")
    : "snapshot";
  add("frames_" + frameType);
  add("bytes_" + frameType, bytes);
  if (kind && resourceKinds.includes(kind)) {
    add("frames_kind_" + kind);
    add("bytes_kind_" + kind, bytes);
  }
}
export function sentHTTPRequest(path: string) {
  add("http_requests");
  const kind = path.includes("/auth/")
    ? "auth"
    : path.includes("/diagnostics/")
      ? "diagnostics"
      : path.includes("/integrations")
        ? "integrations"
        : path.includes("/environment-profiles") ||
            path.includes("/preparation")
          ? "profiles"
          : path.startsWith("/v1/sessions")
            ? "sessions"
            : "other";
  add("http_" + kind);
}
export function receivedHTTPBody(bytes: number) {
  add("http_bytes", bytes);
}
export function browserTraffic(name: "reconnects" | "resyncs") {
  add(name);
}
function observeVisibility() {
  const now = performance.now();
  add(
    visible ? "visible_ms" : "hidden_ms",
    Math.max(0, Math.round(now - observed)),
  );
  observed = now;
  visible = document.visibilityState !== "hidden";
}
export function takeBrowserTraffic() {
  observeVisibility();
  const result = { ...totals };
  for (const key of Object.keys(totals)) delete totals[key];
  return result;
}
if (typeof document !== "undefined")
  document.addEventListener("visibilitychange", observeVisibility);
