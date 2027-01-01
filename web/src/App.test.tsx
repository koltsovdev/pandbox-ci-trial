// @vitest-environment jsdom
import "@testing-library/jest-dom/vitest";
import "./App.test.fixtures";
import { authenticatedFetch, emitWorkspaceProjection, findButtonByText, jsonResponse, ownerWithMFA, terminal } from "./App.test.fixtures";

import {
  act,
  fireEvent,
  render,
  screen,
  waitFor,
  within,
} from "@testing-library/react";
import { describe, expect, it, vi } from "vitest";
import { App } from "./App";
import type { TerminalResource } from "./api";
import { loadPending, savePending } from "./features/new-sandbox/preferences";
import { openAs } from "./features/new-sandbox/wizard.test-utils";

it("confirms unavailable close inspection, keeps cancellation unchanged and exposes pending deletion errors", async () => {
  let sandbox: any = {id: "sandbox-1", status: "ready", capabilities: [], created_at: new Date().toISOString()};
  const deletes: string[] = [];
  let inventoryDelivered = false;
  vi.stubGlobal("fetch", authenticatedFetch(async (path, init) => {
    if (path === "/v1/sessions") return {...jsonResponse({sessions: [sandbox]}), json: async () => {
      inventoryDelivered = true;
      return {sessions: [sandbox]};
    }};
    if (path === "/v1/sessions/sandbox-1/close-check") return {
      ...jsonResponse({error: {code: "close_check_unavailable", message: "Session could not be inspected"}}, 503),
      headers: new Headers({"X-Request-ID": "close-request"}),
    };
    if (init?.method === "DELETE") {
      deletes.push(path);
      sandbox = {...sandbox, status: "deleting", ready_for_work: false, deletion_phase: "delete_resources", operation_id: "delete-operation", provisioning: {revision: 2, stage:"finishing_setup", workspace_prepared:true}};
      return jsonResponse({session: sandbox}, 202);
    }
  }, []));
  render(<App />);
  // Cold initial fixture loading precedes the deletion scenario. Its action
  // assertions retain their ordinary timeout and require the real inventory.
  await waitFor(() => expect(inventoryDelivered).toBe(true), {timeout: 3_000});
  // Wait for the overview with a text query (see findButtonByText).
  fireEvent.click(await findButtonByText("Delete sandbox"));
  let dialog = await screen.findByRole("dialog", {name: "Delete sandbox?"});
  expect(within(dialog).getByText(/Unsaved work cannot be checked/)).toBeVisible();
  expect(within(dialog).getByText(/Files in \/workspace and \/home\/sandbox/)).toBeVisible();
  expect(within(dialog).getByText("Diagnostic reference: close-request")).toBeVisible();
  fireEvent.click(within(dialog).getByRole("button", {name: "Keep sandbox"}));
  expect(deletes).toEqual([]);
  expect(screen.queryByRole("dialog")).not.toBeInTheDocument();
  fireEvent.click(screen.getByRole("button", {name: "Delete sandbox"}));
  dialog = await screen.findByRole("dialog", {name: "Delete sandbox?"});
  fireEvent.click(within(dialog).getByRole("button", {name: "Delete sandbox"}));
  expect(await screen.findByRole("heading", {name: "Deleting sandbox"})).toBeVisible();
  expect(deletes).toEqual(["/v1/sessions/sandbox-1?force=true"]);
  expect(screen.getByText(/Waiting for confirmed cleanup/)).toBeVisible();
  expect(screen.queryByText("Your workspace is ready")).not.toBeInTheDocument();
});

function showMFASettings() {
  const manage = screen.getByText("Manage", { exact: true });
  if (!manage.closest("details")?.open) fireEvent.click(manage);
}

describe("App sandbox and tab UX", () => {

  it("never exposes owner setup and starts with empty sign-in fields", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn().mockResolvedValue(
        jsonResponse(
          {
            error: {
              code: "unauthorized",
              message: "Authentication required",
            },
          },
          401,
        ),
      ),
    );
    render(<App />);
    expect(
      await screen.findByRole("heading", { name: "Sign in" }),
    ).toBeVisible();
    expect(screen.getByLabelText("Username")).toHaveValue("");
    expect(screen.getByLabelText("Password")).toHaveValue("");
    expect(screen.getByLabelText("Password")).toHaveAttribute(
      "autocomplete",
      "current-password",
    );
  });

  it("centers MFA enrollment and returns to the existing Account settings screen", async () => {
    vi.stubGlobal(
      "fetch",
      authenticatedFetch(async (path, init) => {
        if (path === "/api/v1/auth/mfa/setup" && init?.method === "POST")
          return jsonResponse(
            {
              otpauth_uri: "otpauth://totp/Pandbox",
              manual_key: "ABC123",
              qr_png: "data:image/png;base64,AA==",
            },
            201,
          );
      }),
    );
    render(<App />);
    fireEvent.click(await screen.findByRole("button", { name: /Settings/ }));
    fireEvent.click(screen.getByRole("tab", { name: "Account" }));
    expect(
      await screen.findByRole("tabpanel", { name: "Account" }),
    ).toBeVisible();
    fireEvent.click(
      screen.getByRole("button", { name: "Set up two-factor authentication" }),
    );
    const dialog = await screen.findByRole("dialog", {
      name: "Set up two-factor authentication",
    });
    await waitFor(() => expect(dialog).toBeVisible());
    expect(
      within(dialog).getByRole("heading", {
        name: "Set up two-factor authentication",
      }),
    ).toBeVisible();
    expect(within(dialog).getByAltText("TOTP setup QR code")).toBeVisible();
    fireEvent.click(
      within(dialog).getByRole("button", { name: "Back to settings" }),
    );
    expect(
      await screen.findByRole("tabpanel", { name: "Account" }),
    ).toBeVisible();
    expect(screen.getByRole("tab", { name: "Account" })).toHaveAttribute("aria-selected", "true");
  });

  it("separates recovery-code download from final confirmation", async () => {
    vi.stubGlobal(
      "fetch",
      authenticatedFetch(async (path, init) => {
        if (path === "/api/v1/auth/mfa/setup" && init?.method === "POST")
          return jsonResponse(
            {
              otpauth_uri: "otpauth://totp/Pandbox",
              manual_key: "ABC123",
              qr_png: "data:image/png;base64,AA==",
            },
            201,
          );
        if (path === "/api/v1/auth/mfa/confirm" && init?.method === "POST")
          return jsonResponse({
            owner: { id: "owner", username: "owner", mfa_enabled: true },
            recovery_codes: ["alpha", "bravo"],
          });
      }),
    );
    render(<App />);
    fireEvent.click(await screen.findByRole("button", { name: /Settings/ }));
    fireEvent.click(screen.getByRole("tab", { name: "Account" }));
    fireEvent.click(
      await screen.findByRole("button", {
        name: "Set up two-factor authentication",
      }),
    );
    const dialog = await screen.findByRole("dialog", {
      name: "Set up two-factor authentication",
    });
    fireEvent.change(within(dialog).getByLabelText("Six-digit code"), {
      target: { value: "123456" },
    });
    fireEvent.click(
      within(dialog).getByRole("button", {
        name: "Enable two-factor authentication",
      }),
    );
    const recoveryDialog = await screen.findByRole("dialog", {
      name: "Save your recovery codes",
    });
    const download = within(recoveryDialog).getByRole("button", {
      name: "Download codes",
    });
    const complete = within(recoveryDialog).getByRole("button", {
      name: "I saved the codes",
    });
    expect(download).toHaveClass("auth-dialog-secondary");
    expect(complete).toHaveClass("auth-dialog-primary");
    expect(download.parentElement).toBe(complete.parentElement);
    expect(download.parentElement).toHaveClass("auth-dialog-actions");
  });

  it("shows MFA factor details and manages the authenticator from Account", async () => {
    let setupRequests = 0;
    let currentOwner = ownerWithMFA(7, "2026-09-12T09:00:00Z");
    vi.stubGlobal(
      "fetch",
      authenticatedFetch(async (path, init) => {
        if (path === "/api/v1/auth/me")
          return jsonResponse({
            owner: currentOwner,
            auth: {
              credential_type: "browser",
              mfa_enabled: true,
              mfa_required: false,
            },
          });
        if (
          path === "/api/v1/auth/mfa/recovery-codes" &&
          init?.method === "POST"
        ) {
          currentOwner = ownerWithMFA(10, "2026-09-12T11:00:00Z");
          return jsonResponse({
            owner: currentOwner,
            recovery_codes: ["new-alpha", "new-bravo"],
          });
        }
        if (path === "/api/v1/auth/mfa/setup" && init?.method === "POST") {
          setupRequests++;
          return jsonResponse(
            {
              otpauth_uri: "otpauth://totp/Pandbox",
              manual_key: "NEW123",
              qr_png: "data:image/png;base64,AA==",
            },
            201,
          );
        }
      }),
    );
    render(<App />);
    fireEvent.click(await screen.findByRole("button", { name: /Settings/ }));
    fireEvent.click(screen.getByRole("tab", { name: "Account" }));
    const manage = screen.getByText("Manage", { exact: true });
    expect(manage.closest("details")).not.toHaveAttribute("open");
    fireEvent.click(manage);
    expect(screen.getByText("Authenticator app", { exact: true })).toBeVisible();
    expect(screen.getByText("7 remaining")).toBeVisible();
    expect(screen.getByText("Enabled")).toBeVisible();

    fireEvent.click(
      screen.getByRole("button", { name: "Generate new recovery codes" }),
    );
    const recoveryDialog = await screen.findByRole("dialog", {
      name: "Save your recovery codes",
    });
    await waitFor(() =>
      expect(within(recoveryDialog).getByText("new-alpha")).toBeVisible(),
    );
    fireEvent.click(
      within(recoveryDialog).getByRole("button", { name: "I saved the codes" }),
    );
    expect(await screen.findByText("10 remaining")).toBeVisible();
    fireEvent.click(screen.getByRole("tab", { name: "Integrations" }));
    fireEvent.click(screen.getByRole("tab", { name: "Account" }));
    showMFASettings();
    expect(await screen.findByText("10 remaining")).toBeVisible();

    fireEvent.click(
      screen.getByRole("button", { name: "Reconfigure authenticator" }),
    );
    await waitFor(() =>
      expect(
        screen.getByRole("dialog", {
          name: "Set up two-factor authentication",
        }),
      ).toBeVisible(),
    );
    expect(setupRequests).toBe(1);
  });

  it("creates a sandbox with one durable initial Tab intent", async () => {
    let body: any;
    vi.stubGlobal(
      "fetch",
      authenticatedFetch(async (path, init) => {
        if (path === "/v1/sessions" && init?.method === "POST") {
          body = JSON.parse(String(init.body));
          return jsonResponse(
            {
              session: {
                id: "sandbox-1",
                status: "provisioning",
                capabilities: [],
                tools: [],
                initial_terminal: body.initial_terminal,
                created_at: new Date().toISOString(),
              },
            },
            201,
          );
        }
      }),
    );
    render(<App />);
    fireEvent.click(await screen.findByRole("button", { name: /New session/ }));
    const createDialog = await screen.findByRole("dialog", {
      name: "New sandbox",
    });
    openAs("Shell only");
    fireEvent.click(
      within(createDialog).getByRole("button", { name: "Create sandbox" }),
    );
    await vi.waitFor(() =>
      expect(body.initial_terminal).toMatchObject({
        title: "Terminal",
        argv: ["/bin/bash", "--noprofile", "--norc", "-i"],
        working_dir: "/workspace/repo",
      }),
    );
    expect(body.initial_terminal).toMatchObject({ columns: 120, rows: 32 });
    expect(body.initial_terminal.operation_id).toMatch(/^initial-/);
  });

  it("opens the Sandbox overview after its creation becomes display-ready", async () => {
    const operation = "initial-ready";
    savePending("owner", {
      owner: "owner",
      key: "ready-creation",
      initialOperation: operation,
      draft: { repository: "", launch: "terminal", profile: { id: "default", revision: 1 }, agentFullAccess: false },
      state: "accepted",
      sessionId: "sandbox-1",
    });
    vi.stubGlobal(
      "fetch",
      authenticatedFetch(undefined, [
        { ...terminal("initial-tab", "Terminal"), operation_id: operation },
      ]),
    );
    render(<App />);
    expect(await screen.findByLabelText("Terminal terminal")).toBeVisible();
    fireEvent.click(screen.getByRole("button", { name: "Group by sandbox" }));
    fireEvent.click(screen.getByRole("button", { name: /^SANDBOX$/ }));
    expect(
      await screen.findByRole("button", { name: /^Open tab$/ }),
    ).toBeVisible();
    expect(loadPending("owner")).toBeNull();
  });

  it("renders and selects two independent Tabs in one Sandbox", async () => {
    vi.stubGlobal(
      "fetch",
      authenticatedFetch(undefined, [
        terminal("tab-a", "Codex"),
        terminal("tab-b", "Terminal"),
      ]),
    );
    render(<App />);
    const nav = within(await screen.findByRole("navigation", { name: "Sessions" }));
    fireEvent.click(await nav.findByRole("button", { name: /Codex/ }));
    expect(await screen.findByLabelText("Codex terminal")).toBeVisible();
    fireEvent.click(screen.getByRole("button", { name: /^Terminal: Open$/ }));
    expect(await screen.findByLabelText("Terminal terminal")).toBeVisible();
  });

  it("opens and closes one Tab without deleting its Sandbox or sibling", async () => {
    const tabs = [terminal("tab-a", "Codex")];
    const opened = terminal("tab-b", "Terminal");
    const calls: string[] = [];
    vi.stubGlobal(
      "confirm",
      vi.fn(() => true),
    );
    vi.stubGlobal(
      "fetch",
      authenticatedFetch(async (path, init) => {
        calls.push(`${init?.method ?? "GET"} ${path}`);
        if (
          path === "/v1/sessions/sandbox-1/terminals" &&
          init?.method === "POST"
        )
          return jsonResponse({ terminal: opened }, 201);
        if (path === "/v1/terminals/tab-b" && init?.method === "DELETE")
          return jsonResponse({
            terminal: {
              ...opened,
              state: "ended",
              closed_at: new Date().toISOString(),
            },
          });
      }, tabs),
    );
    render(<App />);
    fireEvent.click(await screen.findByRole("button", { name: "Group by sandbox" }));
    fireEvent.click(
      await screen.findByRole("button", { name: /^SANDBOX$/ }),
    );
    fireEvent.click(screen.getByRole("button", { name: /^Open tab$/ }));
    const dialog = screen.getByRole("dialog", { name: "Open tab" });
    fireEvent.click(
      within(dialog).getByRole("button", { name: "Open Terminal" }),
    );
    expect(await screen.findByLabelText("Terminal terminal")).toBeVisible();
    fireEvent.click(screen.getByRole("button", { name: "Close tab" }));
    await vi.waitFor(() =>
      expect(calls).toContain("DELETE /v1/terminals/tab-b"),
    );
    await vi.waitFor(() =>
      expect(
        screen.queryByRole("button", { name: /^TerminalEnded$/ }),
      ).not.toBeInTheDocument(),
    );
    expect(
      calls.some((value) => value.startsWith("DELETE /v1/sessions/")),
    ).toBe(false);
  });

  it.each([
    ["an additional", [terminal("tab-a", "Codex")]],
    ["the first", []],
  ])("keeps %s newly opened Tab mounted until the stream lists it, and removes it once closed", async (_, existing) => {
    const opened = terminal("tab-b", "Terminal");
    vi.stubGlobal("confirm", vi.fn(() => true));
    vi.stubGlobal(
      "fetch",
      authenticatedFetch(async (path, init) => {
        if (path === "/v1/sessions")
          return jsonResponse({
            sessions: [{ id: "sandbox-1", status: "ready", capabilities: [], tools: [], created_at: opened.created_at }],
          });
        if (path === "/v1/sessions/sandbox-1/terminals" && init?.method === "POST")
          return jsonResponse({ terminal: opened }, 201);
        if (path === "/v1/terminals/tab-b" && init?.method === "DELETE")
          return jsonResponse({
            terminal: { ...opened, state: "ended", closed_at: new Date().toISOString() },
          });
        if (path === "/v1/terminals/tab-b") return jsonResponse({ terminal: opened });
      }, existing),
    );
    render(<App />);
    fireEvent.click(await screen.findByRole("button", { name: "Group by sandbox" }));
    fireEvent.click(await screen.findByRole("button", { name: /^SANDBOX$/ }));
    fireEvent.click(screen.getByRole("button", { name: /^Open tab$/ }));
    const dialog = screen.getByRole("dialog", { name: "Open tab" });
    fireEvent.click(within(dialog).getByRole("button", { name: "Open Terminal" }));
    const mounted = await screen.findByLabelText("Terminal terminal");
    const publishWithoutTab = () =>
      // The stream has no terminals entry for a sandbox until it lists a Tab.
      act(async () => emitWorkspaceProjection({ terminals: existing.length ? { "sandbox-1": existing as TerminalResource[] } : {} }));

    await publishWithoutTab();
    expect(await screen.findByLabelText("Terminal terminal")).toBe(mounted);
    const tabButton = () => document.querySelector('button.tab-link[data-terminal-id="tab-b"]');
    expect(tabButton()).toBeInTheDocument();

    fireEvent.click(screen.getByRole("button", { name: "Close tab" }));
    await waitFor(() => expect(tabButton()).not.toBeInTheDocument());
    await publishWithoutTab();
    // A delayed frame can still list the closed Tab as open.
    await act(async () => (globalThis as any).__emitWorkspaceTerminal(opened));
    expect(tabButton()).not.toBeInTheDocument();
    expect(screen.queryByLabelText("Terminal terminal")).not.toBeInTheDocument();
  });

  it("creates and revokes a scoped API token while showing its secret once", async () => {
    let records: any[] = [];
    vi.stubGlobal(
      "fetch",
      authenticatedFetch(async (path, init) => {
        if (path === "/api/v1/service-tokens" && init?.method === "POST") {
          records = [
            {
              id: "token-1",
              name: "automation",
              scopes: ["sessions:read"],
              created_at: new Date().toISOString(),
            },
          ];
          return jsonResponse(
            { service_token: records[0], token: "one-time-secret" },
            201,
          );
        }
        if (path === "/api/v1/service-tokens")
          return jsonResponse({ service_tokens: records });
        if (
          path === "/api/v1/service-tokens/token-1" &&
          init?.method === "DELETE"
        ) {
          records = [];
          return jsonResponse(undefined, 204);
        }
      }),
    );
    render(<App />);
    fireEvent.click(await screen.findByRole("button", { name: /Settings/ }));
    fireEvent.click(screen.getByRole("tab", { name: "Integrations" }));
    fireEvent.click(await screen.findByRole("button", { name: "Create token" }));
    fireEvent.change(await screen.findByLabelText("Token name"), {
      target: { value: "automation" },
    });
    fireEvent.click(within(screen.getByRole("dialog", { name: "Create token" })).getByRole("button", { name: "Create token" }));
    expect(await screen.findByLabelText("Token secret")).toBeVisible();
    expect(screen.getByLabelText("Token secret")).toHaveValue("one-time-secret");
    fireEvent.click(screen.getByRole("button", { name: "I saved the token" }));
    fireEvent.click(await screen.findByText("automation"));
    fireEvent.click(screen.getByRole("button", { name: "Revoke" }));
    fireEvent.click(within(screen.getByRole("dialog", { name: "Revoke token" })).getByRole("button", { name: "Revoke token" }));
    await vi.waitFor(() =>
      expect(screen.queryByText("automation")).not.toBeInTheDocument(),
    );
  });
});

it.each(["completed", "legacy"])(
  "requires explicit deletion of an established failed Sandbox (%s preparation)",
  async preparation => {
    const failed = {
      id: "sandbox-1", status: "failed", ready_for_work: false,
      runtime_reachable: false, capabilities: [], tools: [],
      created_at: "2026-10-06T10:00:00Z",
      failure: "sandbox container stopped; automatic restart is disabled",
      initial_terminal: {operation_id: "old-initial", launch_kind: "terminal"},
      ...(preparation === "completed" ? {project_preparation: {
        state: "succeeded", phase: "complete", generation: 1,
        context_confirmed: true, finished_at: "2026-10-06T10:01:00Z",
      }} : {}),
      provisioning: {revision: 20, state: "failed", stage: "failed", workspace_prepared: true, request_accepted: true, cleanup_pending: true},
    };
    const deletions: string[] = [];
    vi.stubGlobal("fetch", authenticatedFetch(async (path, init) => {
      if (path === "/v1/sessions") return jsonResponse({sessions: [failed]});
      if (path === "/v1/sessions/sandbox-1" && !init?.method) return jsonResponse({session: failed});
      if (path.startsWith("/v1/sessions/sandbox-1") && init?.method === "DELETE") {
        deletions.push(path);
        return jsonResponse({session: {...failed, status: "deleting"}}, 202);
      }
    }, [{...terminal("old-terminal", "Terminal"), operation_id: "old-initial", state: "ended"}]));
    render(<App />);
    await screen.findByRole("heading", {name: "Sandbox unavailable"});
    expect(screen.queryByRole("progressbar")).not.toBeInTheDocument();
    expect(screen.queryByRole("button", {name: "Cancel"})).not.toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", {name: "Delete sandbox"}));
    let dialog = await screen.findByRole("dialog", {name: "Delete sandbox?"});
    expect(within(dialog).getByText(/unsaved changes cannot be checked/)).toBeVisible();
    expect(deletions).toEqual([]);
    fireEvent.click(within(dialog).getByRole("button", {name: "Cancel"}));
    expect(screen.queryByRole("dialog")).not.toBeInTheDocument();
    expect(deletions).toEqual([]);
    fireEvent.click(screen.getByRole("button", {name: "Delete sandbox"}));
    dialog = await screen.findByRole("dialog", {name: "Delete sandbox?"});
    fireEvent.click(within(dialog).getByRole("button", {name: "Delete sandbox"}));
    await waitFor(() => expect(deletions).toEqual(["/v1/sessions/sandbox-1?force=true"]));
  },
);

it("clears the token secret on actual session expiry instead of resubmitting issuance", async () => {
  let issued = false;
  let posts = 0;
  vi.stubGlobal("fetch", authenticatedFetch(async (path, init) => {
    if (path === "/api/v1/service-tokens" && init?.method === "POST") { issued = true; posts++; return jsonResponse({service_token: {id: "issued", name: "expired", scopes: ["sessions:read"]}, token: "expired-secret"}, 201); }
    if (path === "/api/v1/service-tokens") return issued ? jsonResponse({error: {code: "unauthorized", message: "Expired"}}, 401) : jsonResponse({service_tokens: []});
  }));
  render(<App />);
  fireEvent.click(await screen.findByRole("button", {name: /Settings/}));
  fireEvent.click(screen.getByRole("tab", {name: "Integrations"}));
  fireEvent.click(await screen.findByRole("button", { name: "Create token" }));
  fireEvent.change(await screen.findByLabelText("Token name"), {target: {value: "expired"}});
  fireEvent.click(within(screen.getByRole("dialog", { name: "Create token" })).getByRole("button", { name: "Create token" }));
  await screen.findByRole("heading", {name: "Sign in"});
  expect(screen.queryByLabelText("Token secret")).not.toBeInTheDocument();
  expect(screen.getByRole("alert")).toHaveTextContent("Settings → Integrations → Pandbox API to revoke or reissue a token");
  expect(posts).toBe(1);
});
