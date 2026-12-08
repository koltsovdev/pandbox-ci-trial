const settingsSections = ["account", "profiles", "integrations", "statistics"] as const;
export type SettingsSection = (typeof settingsSections)[number];

export type WorkspaceRoute =
  | { kind: "workspace" }
  | { kind: "sandbox"; sandboxId: string; historyId?: string }
  | { kind: "terminal"; sandboxId: string; terminalId: string }
  | { kind: "settings"; section: SettingsSection };

function isSettingsSection(value: string | undefined): value is SettingsSection {
  return settingsSections.some((section) => section === value);
}

function isRouteID(value: string): boolean {
  return value.length > 0 && value !== "." && value !== ".." && !/[/\\\u0000-\u001f\u007f]/u.test(value);
}

function decodeRouteID(segment: string): string | null {
  try {
    const id = decodeURIComponent(segment);
    return isRouteID(id) ? id : null;
  } catch {
    return null;
  }
}

function encodeRouteID(id: string): string {
  if (!isRouteID(id)) throw new RangeError("Invalid workspace route ID");
  return encodeURIComponent(id);
}

export function parseWorkspaceRoute(pathname: string, search = ""): WorkspaceRoute {
  const settings = /^\/settings(?:\/([^/]+))?\/?$/.exec(pathname);
  if (settings) {
    const section = settings[1];
    return { kind: "settings", section: isSettingsSection(section) ? section : "account" };
  }
  const resource = /^\/workspace\/sandboxes\/([^/]+)(?:\/tabs\/([^/]+))?\/?$/.exec(pathname);
  if (!resource) return { kind: "workspace" };
  const sandboxId = decodeRouteID(resource[1]);
  if (!sandboxId) return { kind: "workspace" };
  if (resource[2] === undefined) {
    const historyId = new URLSearchParams(search).get("history");
    return historyId === null ? { kind: "sandbox", sandboxId } : { kind: "sandbox", sandboxId, historyId };
  }
  const terminalId = decodeRouteID(resource[2]);
  return terminalId ? { kind: "terminal", sandboxId, terminalId } : { kind: "workspace" };
}

export function workspaceRoutePath(route: WorkspaceRoute): string {
  switch (route.kind) {
    case "workspace": return "/workspace";
    case "settings": return `/settings/${route.section}`;
    case "sandbox": {
      const path = `/workspace/sandboxes/${encodeRouteID(route.sandboxId)}`;
      return route.historyId === undefined ? path : `${path}?${new URLSearchParams({ history: route.historyId })}`;
    }
    case "terminal": return `/workspace/sandboxes/${encodeRouteID(route.sandboxId)}/tabs/${encodeRouteID(route.terminalId)}`;
  }
}

const stateKey = "pandboxWorkspaceV1";

export interface WorkspaceHistoryEntry {
  chain: string;
  index: number;
  key: string;
}

export function createWorkspaceHistoryEntry(key: string, previous: WorkspaceHistoryEntry | null = null): WorkspaceHistoryEntry {
  return previous ? { chain: previous.chain, index: previous.index + 1, key } : { chain: key, index: 0, key };
}

export function workspaceHistoryState(entry: WorkspaceHistoryEntry) {
  return { [stateKey]: entry };
}

export function readWorkspaceHistoryEntry(state: unknown): WorkspaceHistoryEntry | null {
  if (state === null || typeof state !== "object" || !(stateKey in state)) return null;
  const entry = state[stateKey];
  if (entry === null || typeof entry !== "object" || !("chain" in entry && "index" in entry && "key" in entry)) return null;
  const { chain, index, key } = entry;
  if (typeof chain !== "string" || !chain || typeof key !== "string" || !key) return null;
  if (typeof index !== "number" || !Number.isSafeInteger(index) || index < 0) return null;
  return { chain, index, key };
}

// Compensating navigation has a known offset only between distinct entries
// in the same chain. In particular, a push from Back can reuse an old index.
export function workspaceHistoryOffset(from: WorkspaceHistoryEntry | null, to: WorkspaceHistoryEntry | null): number | null {
  if (!from || !to || from.chain !== to.chain || from.key === to.key || from.index === to.index) return null;
  return to.index - from.index;
}
