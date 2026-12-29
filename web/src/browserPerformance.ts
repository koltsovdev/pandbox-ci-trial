// Only fixed groups and numbers leave the page. Resource URLs are examined
// locally, never retained in the samples or the diagnostics context.
export type BrowserSample = {
  group: string;
  outcome: string;
  total_ms?: number;
  first_ms?: number;
  bytes?: number;
};

const limit = 96;
let samples: BrowserSample[] = [];
let dropped = 0;
let active = false;
let ready = false;
let observer: PerformanceObserver | undefined;
let since = 0;

// Keep these groups in sync with performanceGroup in httpapi/traffic.go.
function apiGroup(path: string) {
  const [, group, , action] = path.replace(/^\/api\//, "/").slice(1).split("/");
  if (path === "/v1/settings/sandbox-limits") return "limits";
  if (path === "/v1/settings/updates") return "updates";
  if (group === "conversations" && action === "history") return "history";
  if (group === "conversations" && (action === "questions" || action === "merge-requests")) return "questions";
  if (group === "sessions" && action === "conversations") return "conversations";
  if (group === "environment-profiles") return "profiles";
  return ["auth", "sessions", "terminals", "repositories", "integrations", "tools",
    "conversations", "questions", "settings", "voice", "diagnostics"].includes(group) ? group : "other";
}

function record(sample: BrowserSample) {
  if (!active) return;
  if (samples.length < limit) samples.push(sample);
  else dropped++;
}

function timing(entry: PerformanceResourceTiming, group: string, outcome: string) {
  if (entry.responseEnd < entry.startTime || !entry.responseEnd) return;
  record({
    group, outcome,
    total_ms: Math.round(entry.responseEnd - entry.startTime),
    first_ms: entry.responseStart > 0 ? Math.round(entry.responseStart - entry.startTime) : undefined,
    bytes: entry.transferSize,
  });
}

function source(entry: PerformanceResourceTiming) {
  if (entry.transferSize > 0) return "network";
  return entry.decodedBodySize > 0 ? "cache" : "unknown";
}

function resources(entries: PerformanceEntry[], main?: string) {
  for (const item of entries) {
    const entry = item as PerformanceResourceTiming;
    if (entry.startTime < since) continue;
    if (main && entry.name === main) {
      timing(entry, "main", source(entry));
      continue;
    }
    if (entry.initiatorType !== "fetch") continue;
    const url = new URL(entry.name, location.href);
    if (url.origin !== location.origin || !/^\/(api\/)?v1\//.test(url.pathname)) continue;
    const status = entry.responseStatus;
    timing(entry, apiGroup(url.pathname), status >= 100 && status < 600 ? Math.floor(status / 100) + "xx" : "unknown");
  }
}

export function enablePerformance(enabled: boolean) {
  if (active === enabled) return;
  active = enabled;
  if (!enabled) {
    observer?.disconnect();
    observer = undefined;
    since = performance.now();
    samples = [];
    dropped = 0;
    return;
  }
  try {
    const nav = performance.getEntriesByType("navigation")[0] as PerformanceNavigationTiming | undefined;
    if (nav && !since) timing(nav, "document", source(nav));
    const main = document.querySelector<HTMLScriptElement>('script[type="module"][src]')?.src;
    // Include requests completed before auth/me, without observing anything
    // until Manager explicitly enables metrics.
    resources(performance.getEntriesByType("resource"), main);
    if (typeof PerformanceObserver !== "undefined") {
      observer = new PerformanceObserver((list, current) => {
        if (current === observer) resources(list.getEntries());
      });
      observer.observe({ entryTypes: ["resource"] });
    }
  } catch {
    // Timing APIs may be unavailable in a restricted browser.
  }
}

export function workspaceReady() {
  if (!active || ready) return;
  ready = true;
  record({ group: "ready", outcome: "ready", total_ms: Math.round(performance.now()) });
}

export function streamDisconnected(group: "workspace" | "events") {
  record({ group, outcome: "disconnect" });
}

export function hasPerformance() {
  return samples.length > 0 || dropped > 0;
}

export function takePerformance() {
  const batch = { samples, dropped };
  samples = [];
  dropped = 0;
  return batch;
}
