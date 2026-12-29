// @vitest-environment jsdom
import { expect, it, vi } from "vitest";
import { streamDisconnected, workspaceReady } from "./browserPerformance";
import { clearConnectionDiagnostics, enableFeedOpens } from "./connectionDiagnostics";

// Navigation timings belong to a fresh document. Keep this module isolated
// from tests that have already switched the authenticated context.
it("measures one live workspace, the entry script, navigation and API groups only when enabled", async () => {
  const fetch = vi.fn(async (_path: string, init: RequestInit) => ({ ok: true, status: 204 }));
  vi.stubGlobal("fetch", fetch);
  let now = 0;
  const script = document.createElement("script");
  script.type = "module";
  script.src = "/assets/PRIVATE.js";
  document.head.append(script);
  const resource = (name: string) => ({
    name, startTime: 10, responseStart: 20, responseEnd: 40, transferSize: 410, decodedBodySize: 900,
    responseStatus: 200, initiatorType: "fetch",
  });
  const routes = [
    ["/v1/conversations/PRIVATE/history", "history"],
    ["/v1/conversations/PRIVATE/history/42/file", "history"],
    ["/v1/conversations/PRIVATE/history-preview", "conversations"],
    ["/v1/conversations/PRIVATE/questions", "questions"],
    ["/v1/conversations/PRIVATE/questions/7/images/0", "questions"],
    ["/v1/conversations/PRIVATE/merge-requests", "questions"],
    ["/v1/conversations/PRIVATE/merge-requests/7/pipeline", "questions"],
    ["/v1/sessions/PRIVATE/conversations", "conversations"],
    ["/v1/sessions/PRIVATE/conversations/42", "conversations"],
    ["/v1/sessions/PRIVATE/conversations-extra", "sessions"],
  ];
  const entries = vi.fn((type: string) => type === "navigation" ? [
    { ...resource(location.href), startTime: 0 },
  ] : [
    { ...resource(script.src), initiatorType: "script", transferSize: 0 },
    resource("/v1/repositories/PRIVATE?token=PRIVATE"),
    resource("/v1/settings/sandbox-limits"),
    resource("/api/v1/voice/transcriptions"),
    ...routes.map(([path]) => resource(path + "?before=PRIVATE")),
    resource("https://example.invalid/v1/terminals/PRIVATE"),
  ]);
  vi.stubGlobal("performance", { now: () => now, getEntriesByType: entries });
  try {
    enableFeedOpens(false);
    workspaceReady();
    streamDisconnected("events");
    expect(entries).not.toHaveBeenCalled();
    enableFeedOpens(true);
    now = 102;
    workspaceReady();
    workspaceReady();
    streamDisconnected("workspace");
    streamDisconnected("events");
    window.dispatchEvent(new Event("pagehide"));
    await Promise.resolve();
    expect(fetch).toHaveBeenCalledTimes(1);
    expect(fetch).toHaveBeenCalledWith("/api/v1/diagnostics/codex-connection", expect.objectContaining({ keepalive: true }));
    const body = String(fetch.mock.calls[0][1].body);
    expect(body).not.toContain("PRIVATE");
    expect(JSON.parse(body).events.at(-1).performance).toMatchObject([
      { group: "document", outcome: "network", total_ms: 40, first_ms: 20 },
      { group: "main", outcome: "cache", total_ms: 30, first_ms: 10, bytes: 0 },
      { group: "repositories", outcome: "2xx" },
      { group: "limits", outcome: "2xx" },
      { group: "voice", outcome: "2xx" },
      ...routes.map(([, group]) => ({ group, outcome: "2xx" })),
      { group: "ready", outcome: "ready", total_ms: 102 },
      { group: "workspace", outcome: "disconnect" },
      { group: "events", outcome: "disconnect" },
    ]);
  } finally {
    enableFeedOpens(false);
    clearConnectionDiagnostics();
    vi.unstubAllGlobals();
    script.remove();
  }
});

it.each([
  { preload: "network", responseStart: 21, transferSize: 240, bytes: 340 },
  { preload: "cache", responseStart: 11, transferSize: 0, bytes: 100 },
  { preload: "missing size", responseStart: 11, transferSize: undefined, bytes: 100 },
])("measures the startup span and first network response with preload source $preload", async ({ responseStart, transferSize, bytes }) => {
  vi.resetModules();
  const { enablePerformance, takePerformance } = await import("./browserPerformance");
  const script = document.createElement("script");
  script.src = "/assets/app.js";
  const lib = document.createElement("link");
  lib.rel = "modulepreload";
  lib.href = "/assets/lib.js";
  document.head.append(script, lib);
  const entries = [
    { name: script.src, startTime: 15, responseStart: 19, responseEnd: 35, transferSize: 100 },
    { name: lib.href, startTime: 10, responseStart, responseEnd: 50, transferSize },
    { name: location.origin + "/assets/graphs.js", startTime: 1, responseEnd: 99, transferSize: 500 },
  ];
  vi.stubGlobal("performance", { now: () => 80, getEntriesByType: (type: string) => type === "resource" ? entries : [] });
  try {
    enablePerformance(true);
    expect(takePerformance().samples).toEqual([
      { group: "main", outcome: "network", total_ms: 40, first_ms: 9, bytes },
    ]);
  } finally {
    enablePerformance(false);
    script.remove();
    lib.remove();
    vi.unstubAllGlobals();
  }
});
