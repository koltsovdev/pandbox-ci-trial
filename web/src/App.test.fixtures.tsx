import { cleanup, getByRole, screen } from "@testing-library/react";
import { afterEach, beforeEach, vi } from "vitest";
import { clearConnectionDiagnostics } from "./connectionDiagnostics";
import type { SandboxLimits } from "./api";
import type { WorkspaceProjection } from "./workspaceStream";

// The first role query of a jsdom window parses jsdom's default stylesheet
// and warms the accessibility code: a one-time cost of hundreds of
// milliseconds, more under load, that otherwise lands inside the first
// test's findByRole budget while the App is still rendering. Pay it once per
// file, before any test runs.
{
  const probe = document.createElement("button");
  probe.textContent = "warm";
  document.body.append(probe);
  getByRole(document.body, "button", { name: "warm" });
  probe.remove();
}

vi.mock("./Terminal", async () => {
  const { useEffect } = await import("react");
  return {
    Terminal: ({
      ariaLabel,
      onResource,
      onDisplayReady,
    }: {
      ariaLabel: string;
      onResource?: (value: any) => void;
      onDisplayReady?: () => void;
    }) => {
      useEffect(() => {
        const event = (globalThis as any).__runtimeEvent;
        if (event) onResource?.(event);
        (globalThis as any).__emitRuntime = onResource;
        onDisplayReady?.();
        return () => {
          delete (globalThis as any).__emitRuntime;
        };
      }, [onResource, onDisplayReady]);
      return <div aria-label={ariaLabel}>terminal</div>;
    },
  };
});
vi.mock("./workspaceStream", () => ({
  automaticNetworkDelay: () => 0,
  WorkspaceCoordinator: class {
    stopped = false;
    projection: any = null;
    constructor(
      _owner: string,
      private publish: (value: any) => void,
    ) {}
    async start() {
      try {
        const { api } = await import("./api");
        const body = await api.sessions();
        const sessions = body.sessions ?? [];
        const projection = {
          state: "live",
          sessions,
          terminals: {},
          terminalLimits: {},
          terminalCursors: {},
          sourceHealth: {},
          sourceObservedAt: {},
          revision: 1,
        };
        this.projection = projection;
        (globalThis as any).__emitWorkspaceProjection = (patch: Partial<WorkspaceProjection>) => {
          if (this.stopped) return;
          this.projection = { ...this.projection, ...patch };
          this.publish(this.projection);
        };
        (globalThis as any).__emitWorkspaceState = (state: string) => {
          if (!this.stopped) {
            this.projection = { ...this.projection, state };
            this.publish(this.projection);
          }
        };
        (globalThis as any).__emitWorkspaceSessions = (sessions: any[]) => {
          if (this.stopped) return;
          this.projection = {
            ...this.projection,
            sessions,
            revision: this.projection.revision + 1,
          };
          this.publish(this.projection);
        };
        (globalThis as any).__emitWorkspaceIntegrations = (
          integrations: any,
        ) => {
          if (this.stopped) return;
          this.projection = {
            ...this.projection,
            integrations,
            revision: this.projection.revision + 1,
          };
          this.publish(this.projection);
        };
        (globalThis as any).__emitWorkspaceTerminal = (
          value: any | null,
          terminalID?: string,
        ) => {
          if (this.stopped || !this.projection) return;
          const next = {
            ...this.projection,
            terminals: { ...this.projection.terminals },
            closedTerminals: value?.closed_at ? [{ id: value.id, session_id: value.session_id }] : [],
            removedTerminalIDs: !value && terminalID ? [terminalID] : [],
            revision: this.projection.revision + 1,
          };
          if (value) {
            const list = [...(next.terminals[value.session_id] ?? [])];
            const index = list.findIndex((item: any) => item.id === value.id);
            if (index < 0) list.push(value);
            else list[index] = value;
            next.terminals[value.session_id] = list.filter(
              (item: any) => !item.closed_at,
            );
          } else if (terminalID) {
            for (const sessionID of Object.keys(next.terminals))
              next.terminals[sessionID] = next.terminals[sessionID].filter(
                (item: any) => item.id !== terminalID,
              );
          }
          this.projection = next;
          this.publish(next);
        };
        if (!this.stopped) this.publish(projection);
        await Promise.allSettled(
          sessions
            .filter((session: any) => session.status !== "deleted")
            .map(async (session: any) => {
              const terminalBody = await api.terminals(session.id);
              if (this.stopped) return;
              projection.terminals = {
                ...projection.terminals,
                [session.id]: terminalBody?.terminals ?? [],
              };
              projection.terminalLimits = {
                ...projection.terminalLimits,
                [session.id]: terminalBody?.terminal_limit ?? 8,
              };
              projection.terminalCursors = {
                ...projection.terminalCursors,
                [session.id]: terminalBody?.next_cursor ?? "",
              };
              this.publish({ ...projection, revision: ++projection.revision });
            }),
        );
      } catch {
        /* Individual tests control unavailable inventory. */
      }
    }
    stop() {
      this.stopped = true;
      delete (globalThis as any).__emitWorkspaceProjection;
      delete (globalThis as any).__emitWorkspaceState;
      delete (globalThis as any).__emitWorkspaceTerminal;
      delete (globalThis as any).__emitWorkspaceIntegrations;
      delete (globalThis as any).__emitWorkspaceSessions;
    }
  },
}));
beforeEach(() =>
  vi.stubGlobal(
    "matchMedia",
    vi.fn().mockReturnValue({
      matches: false,
      addEventListener: vi.fn(),
      removeEventListener: vi.fn(),
    }),
  ),
);
afterEach(() => {
  cleanup();
  window.history.replaceState(null, "", "/");
  clearConnectionDiagnostics();
  localStorage.clear();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

export function terminal(id: string, title: string) {
  return {
    id,
    session_id: "sandbox-1",
    operation_id: `open-${id}`,
    generation: 1,
    title,
    argv: ["/bin/bash", "-i"],
    working_dir: "/workspace/repo",
    environment: [],
    state: "running",
    runtime_incarnation: "runtime",
    controller_epoch: 0,
    earliest_cursor: 1,
    latest_cursor: 0,
    output_truncated: false,
    display_state: "live",
    created_at: new Date().toISOString(),
    updated_at: new Date().toISOString(),
  };
}

export function emitWorkspaceProjection(patch: Partial<WorkspaceProjection>) {
  const emit = (globalThis as any).__emitWorkspaceProjection;
  if (!emit) throw new Error("Workspace fixture has not started");
  emit(patch);
}
export function ownerWithMFA(
  remaining = 7,
  generatedAt = "2026-09-12T09:00:00Z",
) {
  return {
    id: "owner",
    username: "owner",
    setup_state: "active",
    mfa_enabled: true,
    mfa: {
      type: "totp",
      enabled_at: "2026-09-12T09:00:00Z",
      recovery_codes_remaining: remaining,
      recovery_codes_generated_at: generatedAt,
      last_used_at: "2026-09-12T10:30:00Z",
    },
  };
}
// A Manager whose pool is confirmed on 8 vCPU and 16 GiB, with the reserve
// and the new sandbox memory the runtime derives from them, and no saved limits.
export const protectedSandboxLimits: SandboxLimits = {
  settings: { revision: 0 },
  capacity: { cpus: 8, memory_bytes: 16 * 2 ** 30, observed_at: "2026-12-18T10:00:00Z" },
  pool: {
    state: "active", outcome: "protected",
    budget: {
      capacity: { nano_cpus: 8e9, memory_bytes: 16 * 2 ** 30 },
      reserved: { nano_cpus: 2e9, memory_bytes: 3_435_973_836 },
      budget: { nano_cpus: 6e9, memory_bytes: 13_743_685_632 },
    },
    applied: { nano_cpus: 6e9, memory_bytes: 13_743_685_632 },
    sandbox: { nano_cpus: 6e9, memory_bytes: 6_871_318_528 },
    usage: { nano_cpus: 1.25e9, memory_bytes: 2 * 2 ** 30 },
    containers: { sandboxes: 1, services: 0, preparation: 0, outside: 2 },
  },
};
export function authenticatedFetch(
  override?: (path: string, init?: RequestInit) => Promise<any>,
  initialTabs: any[] = [],
) {
  const sandbox = {
    id: "sandbox-1", display_title: "Sandbox sandbox-",
    status: "ready",
    capabilities: [],
    tools: [],
    created_at: new Date().toISOString(),
  };
  return vi.fn(async (path: string, init?: RequestInit) => {
    if(path==="/api/v1/auth/close-preferences") return jsonResponse({delete_sandbox_on_last_tab:false});
    const overridden = await override?.(path, init);
    if (overridden) {
      if (init?.method === "DELETE" && path.startsWith("/v1/terminals/")) {
        const originalJSON=overridden.json;
        overridden.json=async()=>{const body=await originalJSON();return {...body,close:body.close??{operation_id:"close-fixture",session_id:"sandbox-1",state:body.terminal?.closed_at?"closed":"closing"}}};
      }
      return overridden;
    }
    if (path === "/api/v1/api-connections") return jsonResponse({ api_connections: [] });
    if (path === "/api/v1/integrations/mattermost") return jsonResponse({
      server_url: "", public_url: "", detected_public_url: "", bot_id: "", bot_username: "", bound_user_id: "",
      agent_identity_override: "not_checked_yet",
    });
    if (path === "/v1/settings/time-zone" && !init?.method) return jsonResponse({ time_zone: "UTC", revision: 0 });
    if (path === "/v1/settings/git-identity" && !init?.method) return jsonResponse({ name: "", email: "", revision: 0, default: { name: "Pandbox Agent", email: "agent@pandbox.invalid" } });
    if (path === "/v1/settings/sandbox-limits" && !init?.method) return jsonResponse(protectedSandboxLimits);
    if (path === "/v1/settings/sandbox-count" && !init?.method) return jsonResponse({ used: 1, maximum: 32, ceiling: 100, revision: 0 });
    if (path === "/v1/settings/sandbox-names" && !init?.method) return jsonResponse({
      set: "space", revision: 0, sets: [{ key: "space", label: "Space", examples: ["mars", "jupiter", "saturn"] }],
    });
    if (path === "/v1/settings/execution-output") return jsonResponse({
      policy: { revision: 0, execution_output_storage_limit_bytes: 2 ** 30, effective_limit_bytes: 2 ** 30, usage_known: true, retained_bytes: 0, status: "applied" },
    });
    if (path === "/v1/settings/conversation-history") return jsonResponse({
      policy: { revision: 0, conversation_history_limit_bytes: 2 ** 30, min_bytes: 64 * 2 ** 20, max_bytes: 1024 * 2 ** 30 },
      usage: { state: "complete", used_bytes: 0, collections: [], categories: [] },
    });
    if (path === "/api/v1/auth/status")
      return jsonResponse({ configured: true });
    if (path === "/api/v1/auth/me")
      return jsonResponse({
        owner: { id: "owner", username: "owner", setup_state: "active" },
      });
    if (path === "/v1/sessions")
      return jsonResponse({ sessions: initialTabs.length ? [sandbox] : [] });
    if (path === "/v1/environment-profiles")
      return jsonResponse({
        server_time: new Date().toISOString(),
        profiles: [
          {
            id: "default",
            name: "Default",
            revision: 1,
            definition: {
              tools: [
                { id: "codex", selector: { kind: "latest" } },
                { id: "gitlab-cli", selector: { kind: "latest" } },
              ],
              services: [],
            },
            status: "ready",
            desired: {
              environment_fingerprint: "fixture",
              tools: [],
              services: [],
              workspace_image: "fixture@sha256:123",
            },
            ready: {
              environment_fingerprint: "fixture",
              tools: [
                { id: "codex", version: "0.153.1" },
                { id: "gitlab-cli", version: "1.116.0" },
              ],
              services: [],
              workspace_image: "fixture@sha256:123",
              valid_until: new Date(Date.now() + 120_000).toISOString(),
            },
          },
        ],
      });
    if (path === "/v1/sessions/sandbox-1/terminals?include_closed=false")
      return jsonResponse({
        terminals: initialTabs,
        terminal_limit: 8,
        next_cursor: "",
      });
    if (path === "/v1/tools")
      return jsonResponse({
        tools: [
          {
            name: "codex",
            latest_version: "0.153.1",
            latest_releases: [{ version: "0.153.1", artifact_status: "ready" }],
            previously_used: [],
            checked_at: new Date().toISOString(),
            cached: false,
          },
          {
            name: "gitlab-cli",
            latest_version: "1.116.0",
            latest_releases: [{ version: "1.116.0", artifact_status: "ready" }],
            previously_used: [],
            checked_at: new Date().toISOString(),
            cached: false,
          },
        ],
      });
    if (path === "/api/v1/integrations")
      return jsonResponse({
        integrations: {
          gitlab: false,
          codex_connection: {can_launch: false,  state: "not_connected" },
        },
      });
    if (path === "/api/v1/integrations/codex/login/current")
      return jsonResponse(undefined, 204);
    return jsonResponse({});
  });
}
export function jsonResponse(body: unknown, status = 200) {
  return { ok: status >= 200 && status < 300, status, json: async () => body };
}

// Waits for a button with a text query, then asserts its role and name. A
// role query rescans the styles of the whole App on every attempt; polled
// while the App renders, it starves the render it waits for.
export async function findButtonByText(name: string) {
  await screen.findByText(name, { selector: "button" });
  return screen.getByRole("button", { name });
}
