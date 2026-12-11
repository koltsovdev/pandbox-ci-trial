import {flushDiagnosticBatch} from "./diagnosticBatch.test.fixtures";
// @vitest-environment jsdom
import "@testing-library/jest-dom/vitest";
import "./App.test.fixtures";
import { authenticatedFetch, findButtonByText, jsonResponse, ownerWithMFA, terminal } from "./App.test.fixtures";

import {
  act,
  fireEvent,
  render,
  screen,
  waitFor,
  within,
} from "@testing-library/react";
import { describe, expect, it, vi } from "vitest";
import { App, mergePIDSamples, mergeTerminalResource, pidChartData } from "./App";
import { loadPending, savePending } from "./features/new-sandbox/preferences";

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

it("shows a deletion blocker and its operation reference from the authoritative snapshot", async () => {
  const sandbox = {id: "sandbox-1", status: "deleting", ready_for_work: false, provisioning: {revision:3,stage:"finishing_setup"}, deletion_phase: "delete_resources", deletion_error: "service_volume_remove_failed", operation_id: "blocked-delete", capabilities: [], created_at: new Date().toISOString()};
  vi.stubGlobal("fetch", authenticatedFetch(async path => {
    if (path === "/v1/sessions") return jsonResponse({sessions: [sandbox]});
  }, [terminal("pending-old-tab", "Pending old tab")]));
  render(<App />);
  expect(await screen.findByRole("heading", {name: "Deletion blocked"})).toBeVisible();
  expect(screen.getByText("Reason: service_volume_remove_failed")).toBeVisible();
  expect(screen.getByText("Diagnostic reference: blocked-delete")).toBeVisible();
  expect(screen.getByRole("button", {name: "Force delete"})).toBeEnabled();
  expect(screen.queryByText("terminal", {exact:true})).not.toBeInTheDocument();
});

it("merges live process samples without rolling back and marks honest chart gaps", () => {
  const base = {
    sandbox_id: "sandbox",
    container_id: "container",
    runtime_incarnation: "runtime-a",
    pids_max: 512,
    pids_unlimited: false,
  };
  const merged = mergePIDSamples(
    [{ ...base, observed_at: "2026-09-15T12:00:10Z", pids_current: 20 }],
    [
      { ...base, observed_at: "2026-09-15T12:00:00Z", pids_current: 10 },
      {
        ...base,
        runtime_incarnation: "runtime-b",
        observed_at: "2026-09-15T12:00:30Z",
        pids_current: 30,
      },
    ],
  );
  expect(merged.map((sample) => sample.pids_current)).toEqual([10, 20, 30]);
  expect(pidChartData(merged)).toEqual([
    { time: Date.parse("2026-09-15T12:00:00Z"), Processes: 10, Limit: 512 },
    { time: Date.parse("2026-09-15T12:00:10Z"), Processes: 20, Limit: 512 },
    { time: Date.parse("2026-09-15T12:00:20Z"), Processes: null, Limit: null },
    { time: Date.parse("2026-09-15T12:00:30Z"), Processes: 30, Limit: 512 },
  ]);
});

it("expires process samples by wall-clock time without inventing zeroes", () => {
  const observedAt = Date.parse("2026-09-15T12:00:00Z");
  const sample = {
    sandbox_id: "sandbox",
    container_id: "container",
    runtime_incarnation: "runtime",
    observed_at: new Date(observedAt).toISOString(),
    pids_current: 42,
    pids_max: 512,
    pids_unlimited: false,
  };
  expect(pidChartData([sample], observedAt + 3 * 60 * 60 * 1_000)).toHaveLength(1);
  expect(
    pidChartData([sample], observedAt + 3 * 60 * 60 * 1_000 + 1),
  ).toEqual([]);
});

it("keeps 30 second PID samples continuous and gaps missed samples and runtime changes", () => {
  const start = Date.parse("2026-09-15T12:00:00Z");
  const sample = (seconds: number, current: number, incarnation = "runtime-a") => ({
    sandbox_id: "sandbox",
    container_id: "container",
    runtime_incarnation: incarnation,
    observed_at: new Date(start + seconds * 1_000).toISOString(),
    pids_current: current,
    pids_max: 512,
    pids_unlimited: false,
  });
  const chart = pidChartData([
    sample(0, 10),
    sample(30, 20),
    sample(60, 30),
    sample(120, 40),
    sample(150, 50, "runtime-b"),
  ]);
  expect(chart.map(({ time, Processes }) => [(time - start) / 1_000, Processes])).toEqual([
    [0, 10], [30, 20], [60, 30], [90, null], [120, 40], [135, null], [150, 50],
  ]);
});

function showMFASettings() {
  const manage = screen.getByText("Manage", { exact: true });
  if (!manage.closest("details")?.open) fireEvent.click(manage);
}

describe("App sandbox and tab UX", () => {
  it("keeps repository listing out of Workspace polling and loads once per open form", async () => {
    let repositoryRequests = 0;
    const pollingSandbox = {
      id: "polling",
      status: "provisioning",
      capabilities: [],
      tools: [],
      created_at: new Date().toISOString(),
    };
    vi.stubGlobal(
      "fetch",
      authenticatedFetch(async (path) => {
        if (path === "/api/v1/integrations")
          return jsonResponse({ integrations: { gitlab: true, codex_connection: {can_launch: false,  state: "not_connected" } } });
        if (path === "/v1/sessions")
          return jsonResponse({ sessions: [pollingSandbox] });
        if (path === "/v1/sessions/polling/terminals?include_closed=false")
          return jsonResponse({
            terminals: [],
            terminal_limit: 8,
            next_cursor: "",
          });
        if (path.startsWith("/v1/repositories?")) {
          repositoryRequests++;
          return jsonResponse(
            { error: { message: "upstream unavailable" } },
            502,
          );
        }
      }),
    );
    render(<App />);
    expect(
      await screen.findByRole("button", { name: /New session/ }),
    ).toBeVisible();
    await new Promise((resolve) => setTimeout(resolve, 1_400));
    expect(repositoryRequests).toBe(0);
    fireEvent.click(screen.getByRole("button", { name: /New session/ }));
    await waitFor(() => expect(repositoryRequests).toBe(1), { timeout: 2_000 });
    await new Promise((resolve) => setTimeout(resolve, 1_500));
    expect(repositoryRequests).toBe(1);
  }, 10_000);

  it("resolves existing Sandbox repository names independently with bounded concurrency", async () => {
    const sessions = ["1", "2", "3", "4"].map((id) => ({
      id: `sandbox-${id}`,
      repository_id: id,
      status: "ready",
      capabilities: [],
      tools: [],
      created_at: new Date().toISOString(),
    }));
    const resolvers = new Map<string, () => void>();
    let active = 0;
    let peak = 0;
    let calls = 0;
    vi.stubGlobal(
      "fetch",
      authenticatedFetch(async (path) => {
        if (path === "/api/v1/integrations")
          return jsonResponse({ integrations: { gitlab: true, codex_connection: {can_launch: false,  state: "not_connected" } } });
        if (path === "/v1/sessions") return jsonResponse({ sessions });
        if (path.includes("/terminals?"))
          return jsonResponse({
            terminals: [],
            terminal_limit: 8,
            next_cursor: "",
          });
        const match = path.match(/^\/v1\/repositories\/(\d+)$/);
        if (match) {
          calls++;
          active++;
          peak = Math.max(peak, active);
          await new Promise<void>((resolve) =>
            resolvers.set(match[1], resolve),
          );
          active--;
          return jsonResponse({
            repository: {
              id: Number(match[1]),
              name: `repository-${match[1]}`,
              path_with_namespace: `team/repository-${match[1]}`,
              default_branch: "main",
            },
          });
        }
      }),
    );
    render(<App />);
    await vi.waitFor(() => expect(calls).toBe(3));
    resolvers.get("1")!();
    resolvers.get("2")!();
    resolvers.get("3")!();
    await vi.waitFor(() => expect(calls).toBe(4));
    resolvers.get("4")!();
    fireEvent.click(await screen.findByRole("button", { name: "Group by sandbox" }));
    expect((await screen.findAllByText("team/repository-1")).length).toBeGreaterThan(0);
    expect((await screen.findAllByText("team/repository-4")).length).toBeGreaterThan(0);
    expect(peak).toBe(3);
  });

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

  it("uses the approved Sessions navigation", async () => {
    vi.stubGlobal("fetch", authenticatedFetch());
    render(<App />);
    expect(
      await screen.findByRole("navigation", { name: "Sessions" }),
    ).toBeVisible();
    expect(screen.getByRole("button", { name: /New session/ })).toBeVisible();
    expect(screen.queryByRole("button", { name: "Group by sandbox" })).not.toBeInTheDocument();
  });

  it("shows accessible MFA warnings in Settings and Account until activation", async () => {
    vi.stubGlobal("fetch", authenticatedFetch());
    render(<App />);
    const settings = await screen.findByRole("button", { name: /Settings/ });
    expect(
      within(settings).getByLabelText(
        "Two-factor authentication is not enabled",
      ),
    ).toBeVisible();
    fireEvent.click(settings);
    const account = await screen.findByRole("tab", { name: "Account" });
    expect(
      within(account).getByLabelText(
        "Two-factor authentication is not enabled",
      ),
    ).toBeVisible();
    expect(account).toHaveAttribute("aria-selected", "true");
    expect(account).toHaveAccessibleDescription("Two-factor authentication is not enabled");
    expect(screen.getByRole("tabpanel", { name: "Account" })).toHaveTextContent("Use an authenticator app to secure sign-in.");
    expect(screen.getByRole("button", { name: "Set up two-factor authentication" })).toBeVisible();
  });

  it("expires a provider verification in the UI without waiting for another response", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    try {
      vi.stubGlobal("fetch", authenticatedFetch(async (path) => {
        if (path === "/api/v1/integrations") return jsonResponse({ integrations: {
          gitlab: false,
          codex_connection: {can_launch: true,  state: "connected", generation: "g", revision: 1, last_success_at: new Date().toISOString(), fresh_until: new Date(Date.now() + 120_000).toISOString(), fresh_for_ms: 120_000 },
        } });
      }));
      render(<App />);
      fireEvent.click(await screen.findByRole("button", { name: /Settings/ }));
      fireEvent.click(screen.getByRole("tab", { name: "Integrations" }));
      expect(await screen.findByText("Connected")).toBeVisible();
      await act(async () => { await vi.advanceTimersByTimeAsync(121_000); });
      await waitFor(() => expect(screen.getByText("Connection unavailable")).toBeVisible());
    } finally {
      vi.useRealTimers();
    }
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

  it("keeps recovery generation busy until a fresh-auth retry settles", async () => {
    let posts = 0;
    let release: () => void = () => undefined;
    const delayed = new Promise<void>((resolve) => {
      release = resolve;
    });
    vi.stubGlobal(
      "fetch",
      authenticatedFetch(async (path, init) => {
        if (path === "/api/v1/auth/me")
          return jsonResponse({
            owner: ownerWithMFA(),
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
          posts++;
          if (posts === 1)
            return jsonResponse(
              {
                error: {
                  code: "recent_auth_required",
                  message: "Recent authentication required",
                },
              },
              403,
            );
          await delayed;
          return jsonResponse({
            owner: ownerWithMFA(10),
            recovery_codes: ["only-valid-alpha", "only-valid-bravo"],
          });
        }
        if (path === "/api/v1/auth/fresh" && init?.method === "POST")
          return jsonResponse({});
      }),
    );
    render(<App />);
    fireEvent.click(await screen.findByRole("button", { name: /Settings/ }));
    showMFASettings();
    fireEvent.click(
      await screen.findByRole("button", {
        name: "Generate new recovery codes",
      }),
    );
    const fresh = await screen.findByRole("dialog", {
      name: "Confirm this sensitive action",
    });
    fireEvent.change(within(fresh).getByLabelText("Password"), {
      target: { value: "correct horse battery staple" },
    });
    fireEvent.change(within(fresh).getByLabelText("Authentication code"), {
      target: { value: "123456" },
    });
    fireEvent.click(within(fresh).getByRole("button", { name: "Continue" }));
    await vi.waitFor(() => expect(posts).toBe(2));
    const busy = await screen.findByRole("button", { name: "Generating…" });
    expect(busy).toBeDisabled();
    fireEvent.click(busy);
    expect(posts).toBe(2);
    release();
    await waitFor(() =>
      expect(
        within(
          screen.getByRole("dialog", { name: "Save your recovery codes" }),
        ).getByText("only-valid-alpha"),
      ).toBeVisible(),
    );
  });

  it("shows a recovery retry error after fresh auth and releases ownership on cancel", async () => {
    let posts = 0;
    let failRetry = false;
    vi.stubGlobal(
      "fetch",
      authenticatedFetch(async (path, init) => {
        if (path === "/api/v1/auth/me")
          return jsonResponse({
            owner: ownerWithMFA(),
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
          posts++;
          if (posts === 1 || posts === 2)
            return jsonResponse(
              {
                error: {
                  code: "recent_auth_required",
                  message: "Recent authentication required",
                },
              },
              403,
            );
          if (failRetry)
            return jsonResponse(
              {
                error: {
                  code: "temporary",
                  message: "Recovery codes could not be generated",
                },
              },
              503,
            );
        }
        if (path === "/api/v1/auth/fresh" && init?.method === "POST")
          return jsonResponse({});
      }),
    );
    render(<App />);
    fireEvent.click(await screen.findByRole("button", { name: /Settings/ }));
    showMFASettings();
    fireEvent.click(
      await screen.findByRole("button", {
        name: "Generate new recovery codes",
      }),
    );
    fireEvent.click(
      within(
        await screen.findByRole("dialog", {
          name: "Confirm this sensitive action",
        }),
      ).getByRole("button", { name: "Cancel" }),
    );
    expect(posts).toBe(1);
    expect(
      await screen.findByRole("button", {
        name: "Generate new recovery codes",
      }),
    ).toBeEnabled();

    failRetry = true;
    fireEvent.click(
      screen.getByRole("button", { name: "Generate new recovery codes" }),
    );
    const fresh = await screen.findByRole("dialog", {
      name: "Confirm this sensitive action",
    });
    fireEvent.change(within(fresh).getByLabelText("Password"), {
      target: { value: "correct horse battery staple" },
    });
    fireEvent.change(within(fresh).getByLabelText("Authentication code"), {
      target: { value: "123456" },
    });
    fireEvent.click(within(fresh).getByRole("button", { name: "Continue" }));
    expect(await screen.findByRole("alert")).toHaveTextContent(
      "Recovery codes could not be generated",
    );
    expect(posts).toBe(3);
  });

  it.each(["recent_auth_required", "mfa_required"] as const)(
    "ignores a delayed %s response after sign out",
    async (errorCode) => {
      let releaseRecovery: (response: any) => void = () => undefined;
      const delayedRecovery = new Promise<any>((resolve) => {
        releaseRecovery = resolve;
      });
      let recoveryRequests = 0;
      vi.stubGlobal(
        "fetch",
        authenticatedFetch(async (path, init) => {
          if (path === "/api/v1/auth/me")
            return jsonResponse({
              owner: ownerWithMFA(),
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
            recoveryRequests++;
            return delayedRecovery;
          }
          if (path === "/api/v1/auth/logout" && init?.method === "POST")
            return jsonResponse(undefined, 204);
        }),
      );
      render(<App />);
      fireEvent.click(await screen.findByRole("button", { name: /Settings/ }));
      showMFASettings();
      fireEvent.click(
        await screen.findByRole("button", {
          name: "Generate new recovery codes",
        }),
      );
      await vi.waitFor(() => expect(recoveryRequests).toBe(1));
      fireEvent.click(screen.getByRole("button", { name: "Sign out" }));
      expect(
        await screen.findByRole("heading", { name: "Sign in" }),
      ).toBeVisible();

      releaseRecovery(
        jsonResponse(
          { error: { code: errorCode, message: "Authentication required" } },
          403,
        ),
      );
      await new Promise((resolve) => setTimeout(resolve, 0));
      expect(screen.getByRole("heading", { name: "Sign in" })).toBeVisible();
      expect(
        screen.queryByRole("dialog", { name: "Confirm this sensitive action" }),
      ).not.toBeInTheDocument();
    },
  );

  it("retains recovery action ownership when global MFA joins fresh auth", async () => {
    let recoveryRequests = 0;
    vi.stubGlobal(
      "fetch",
      authenticatedFetch(async (path, init) => {
        if (path === "/api/v1/auth/me")
          return jsonResponse({
            owner: ownerWithMFA(),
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
          recoveryRequests++;
          return jsonResponse(
            {
              error: {
                code: "recent_auth_required",
                message: "Recent authentication required",
              },
            },
            403,
          );
        }
        if (path === "/api/v1/auth/recheck" && init?.method === "POST")
          return jsonResponse({
            next_action: "authenticated",
            owner: ownerWithMFA(),
          });
      }),
    );
    render(<App />);
    fireEvent.click(await screen.findByRole("button", { name: /Settings/ }));
    showMFASettings();
    fireEvent.click(
      await screen.findByRole("button", {
        name: "Generate new recovery codes",
      }),
    );
    const fresh = await screen.findByRole("dialog", {
      name: "Confirm this sensitive action",
    });
    await waitFor(() => expect(fresh).toBeVisible());
    fireEvent.change(within(fresh).getByLabelText("Authentication code"), { target: { value: "123456" } });
    await act(async () => { window.dispatchEvent(new CustomEvent("pandbox-auth-required")); });
    expect(fresh).toBeVisible();
    expect(document.querySelector(".app-shell")?.closest("[inert]")).not.toBeNull();
    expect(within(fresh).getByLabelText("Authentication code")).toHaveValue("123456");
    fireEvent.click(within(fresh).getByRole("button", { name: "Cancel" }));
    // Cancel releases the explicit action; daily MFA still requires confirmation.
    const verification = await screen.findByRole("main", { name: "Verify your identity" });
    fireEvent.change(within(verification).getByLabelText("Authentication code"), { target: { value: "123456" } });
    fireEvent.click(within(verification).getByRole("button", { name: "Verify" }));
    await waitFor(() => expect(screen.queryByRole("main", { name: "Verify your identity" })).not.toBeInTheDocument());

    fireEvent.click(await screen.findByRole("button", { name: /Settings/ }));
    showMFASettings();
    expect(
      await screen.findByRole("button", { name: "Reconfigure authenticator" }),
    ).toBeEnabled();
    expect(
      screen.getByRole("button", { name: "Generate new recovery codes" }),
    ).toBeEnabled();
    expect(
      screen.getByRole("button", { name: "Disable two-factor authentication" }),
    ).toBeEnabled();
    fireEvent.click(
      screen.getByRole("button", { name: "Generate new recovery codes" }),
    );
    await vi.waitFor(() => expect(recoveryRequests).toBe(2));
  });

  it("still requires MFA for a current authenticated request", async () => {
    vi.stubGlobal(
      "fetch",
      authenticatedFetch(async (path) => {
        if (path === "/api/v1/auth/me")
          return jsonResponse({
            owner: ownerWithMFA(),
            auth: {
              credential_type: "browser",
              mfa_enabled: true,
              mfa_required: false,
            },
          });
        if (path === "/v1/sessions")
          return jsonResponse(
            {
              error: { code: "mfa_required", message: "Verify your identity" },
            },
            403,
          );
      }),
    );
    render(<App />);
    const verification = await screen.findByRole("main", { name: "Verify your identity" });
    await waitFor(() => expect(verification).toBeVisible());
  });

  it.each([
    ["Reconfigure authenticator", "/api/v1/auth/mfa/setup", "POST"],
    ["Disable two-factor authentication", "/api/v1/auth/mfa", "DELETE"],
  ] as const)(
    "ignores delayed initial %s responses after sign out",
    async (label, actionPath, method) => {
      let releaseAction: (response: any) => void = () => undefined;
      const delayedAction = new Promise<any>((resolve) => {
        releaseAction = resolve;
      });
      let actionRequests = 0;
      vi.stubGlobal(
        "fetch",
        authenticatedFetch(async (path, init) => {
          if (path === "/api/v1/auth/me")
            return jsonResponse({
              owner: ownerWithMFA(),
              auth: {
                credential_type: "browser",
                mfa_enabled: true,
                mfa_required: false,
              },
            });
          if (path === actionPath && init?.method === method) {
            actionRequests++;
            return delayedAction;
          }
          if (path === "/api/v1/auth/logout" && init?.method === "POST")
            return jsonResponse(undefined, 204);
        }),
      );
      render(<App />);
      fireEvent.click(await screen.findByRole("button", { name: /Settings/ }));
      showMFASettings();
      fireEvent.click(await screen.findByRole("button", { name: label }));
      await vi.waitFor(() => expect(actionRequests).toBe(1));
      fireEvent.click(screen.getByRole("button", { name: "Sign out" }));
      expect(
        await screen.findByRole("heading", { name: "Sign in" }),
      ).toBeVisible();
      releaseAction(
        jsonResponse(
          {
            error: {
              code: "recent_auth_required",
              message: "Recent authentication required",
            },
          },
          403,
        ),
      );
      await new Promise((resolve) => setTimeout(resolve, 0));
      expect(screen.getByRole("heading", { name: "Sign in" })).toBeVisible();
      expect(screen.queryByRole("dialog")).not.toBeInTheDocument();
    },
  );

  it("closes authenticated work admission while logout is pending", async () => {
    let releaseLogout: () => void = () => undefined;
    const pendingLogout = new Promise<void>((resolve) => {
      releaseLogout = resolve;
    });
    let setupRequests = 0;
    vi.stubGlobal(
      "fetch",
      authenticatedFetch(async (path, init) => {
        if (path === "/api/v1/auth/me")
          return jsonResponse({
            owner: ownerWithMFA(),
            auth: {
              credential_type: "browser",
              mfa_enabled: true,
              mfa_required: false,
            },
          });
        if (path === "/api/v1/auth/mfa/setup" && init?.method === "POST") {
          setupRequests++;
          return jsonResponse(
            {
              error: {
                code: "recent_auth_required",
                message: "Recent authentication required",
              },
            },
            403,
          );
        }
        if (path === "/api/v1/auth/logout" && init?.method === "POST") {
          await pendingLogout;
          return jsonResponse(undefined, 204);
        }
      }),
    );
    render(<App />);
    fireEvent.click(await screen.findByRole("button", { name: /Settings/ }));
    showMFASettings();
    const staleReconfigure = await screen.findByRole("button", {
      name: "Reconfigure authenticator",
    });
    fireEvent.click(screen.getByRole("button", { name: "Sign out" }));
    expect(await screen.findByRole("status")).toHaveTextContent("Signing out…");
    expect(
      screen.queryByRole("tabpanel", { name: "Account" }),
    ).not.toBeInTheDocument();

    fireEvent.click(staleReconfigure);
    window.dispatchEvent(new CustomEvent("pandbox-auth-required"));
    expect(screen.getByRole("status")).toHaveTextContent("Signing out…");
    expect(setupRequests).toBe(0);

    releaseLogout();
    expect(
      await screen.findByRole("heading", { name: "Sign in" }),
    ).toBeVisible();
    expect(
      screen.queryByRole("heading", { name: "Verify your identity" }),
    ).not.toBeInTheDocument();
  });

  it("returns to Account with a working retry after enrollment fails following fresh auth", async () => {
    let setupRequests = 0;
    vi.stubGlobal(
      "fetch",
      authenticatedFetch(async (path, init) => {
        if (path === "/api/v1/auth/me")
          return jsonResponse({
            owner: ownerWithMFA(),
            auth: {
              credential_type: "browser",
              mfa_enabled: true,
              mfa_required: false,
            },
          });
        if (path === "/api/v1/auth/mfa/setup" && init?.method === "POST") {
          setupRequests++;
          if (setupRequests === 1)
            return jsonResponse(
              {
                error: {
                  code: "recent_auth_required",
                  message: "Recent authentication required",
                },
              },
              403,
            );
          if (setupRequests === 2)
            return jsonResponse(
              {
                error: {
                  code: "temporary",
                  message: "Enrollment temporarily failed",
                },
              },
              503,
            );
          return jsonResponse(
            {
              otpauth_uri: "otpauth://totp/Pandbox",
              manual_key: "RETRY123",
              qr_png: "data:image/png;base64,AA==",
            },
            201,
          );
        }
        if (path === "/api/v1/auth/fresh" && init?.method === "POST")
          return jsonResponse({});
      }),
    );
    render(<App />);
    fireEvent.click(await screen.findByRole("button", { name: /Settings/ }));
    showMFASettings();
    fireEvent.click(
      await screen.findByRole("button", { name: "Reconfigure authenticator" }),
    );
    const fresh = await screen.findByRole("dialog", {
      name: "Confirm this sensitive action",
    });
    fireEvent.change(within(fresh).getByLabelText("Password"), {
      target: { value: "correct horse battery staple" },
    });
    fireEvent.change(within(fresh).getByLabelText("Authentication code"), {
      target: { value: "123456" },
    });
    fireEvent.click(within(fresh).getByRole("button", { name: "Continue" }));
    expect(await screen.findByRole("alert")).toHaveTextContent(
      "Enrollment temporarily failed",
    );
    await waitFor(() =>
      expect(
        screen.queryByRole("dialog", { name: "Confirm this sensitive action" }),
      ).not.toBeInTheDocument(),
    );
    fireEvent.click(
      screen.getByRole("button", { name: "Reconfigure authenticator" }),
    );
    const enrollment = await screen.findByRole("dialog", {
      name: "Set up two-factor authentication",
    });
    await waitFor(() => expect(enrollment).toBeVisible());
    expect(setupRequests).toBe(3);
  });

  it.each([
    [
      "success",
      true,
      {
        owner: ownerWithMFA(10),
        recovery_codes: ["retired-alpha", "retired-bravo"],
      },
    ],
    [
      "error",
      false,
      { error: { code: "temporary", message: "Retired enrollment failure" } },
    ],
  ] as const)(
    "ignores a delayed enrollment confirmation %s after session expiry",
    async (_outcome, confirmationOK, confirmationBody) => {
      let confirmRequests = 0;
      let releaseConfirmation: (response: any) => void = () => undefined;
      const delayedConfirmation = new Promise<any>((resolve) => {
        releaseConfirmation = resolve;
      });
      vi.stubGlobal(
        "fetch",
        authenticatedFetch(async (path, init) => {
          if (path === "/api/v1/auth/me")
            return jsonResponse({
              owner: ownerWithMFA(),
              auth: {
                credential_type: "browser",
                mfa_enabled: true,
                mfa_required: false,
              },
            });
          if (path === "/api/v1/auth/mfa/setup" && init?.method === "POST")
            return jsonResponse(
              {
                otpauth_uri: "otpauth://totp/Pandbox",
                manual_key: "CONFIRM123",
                qr_png: "data:image/png;base64,AA==",
              },
              201,
            );
          if (path === "/api/v1/auth/mfa/confirm" && init?.method === "POST") {
            confirmRequests++;
            return delayedConfirmation;
          }
        }),
      );
      render(<App />);
      fireEvent.click(await screen.findByRole("button", { name: /Settings/ }));
      showMFASettings();
      fireEvent.click(
        await screen.findByRole("button", {
          name: "Reconfigure authenticator",
        }),
      );
      const enrollment = await screen.findByRole("dialog", {
        name: "Set up two-factor authentication",
      });
      fireEvent.change(within(enrollment).getByLabelText("Six-digit code"), {
        target: { value: "123456" },
      });
      fireEvent.click(
        within(enrollment).getByRole("button", {
          name: "Enable two-factor authentication",
        }),
      );
      await vi.waitFor(() => expect(confirmRequests).toBe(1));
      expect(
        within(enrollment).getByRole("button", { name: "Enabling…" }),
      ).toBeDisabled();
      expect(within(enrollment).getByRole("button", { name: "Back to settings" })).toBeDisabled();
      await act(async () => window.dispatchEvent(new Event("pandbox-session-lost")));
      expect(
        await screen.findByRole("heading", { name: "Sign in" }),
      ).toBeVisible();

      releaseConfirmation(
        jsonResponse(confirmationBody, confirmationOK ? 200 : 503),
      );
      await new Promise((resolve) => setTimeout(resolve, 0));
      expect(screen.getByRole("heading", { name: "Sign in" })).toBeVisible();
      expect(screen.queryByText("retired-alpha")).not.toBeInTheDocument();
      expect(
        screen.queryByText("Retired enrollment failure"),
      ).not.toBeInTheDocument();
      expect(confirmRequests).toBe(1);
    },
  );

  it.each([
    ["success", true, {}],
    [
      "error",
      false,
      { error: { code: "unauthorized", message: "Stale fresh-auth error" } },
    ],
  ] as const)(
    "keeps newly generated recovery codes when a retired fresh-auth %s arrives after sign-in",
    async (_outcome, freshOK, freshBody) => {
      let recoveryRequests = 0;
      let releaseFreshBody: (body: unknown) => void = () => undefined;
      const delayedFreshBody = new Promise<unknown>((resolve) => {
        releaseFreshBody = resolve;
      });
      vi.stubGlobal(
        "fetch",
        authenticatedFetch(async (path, init) => {
          if (path === "/api/v1/auth/login") return jsonResponse({ owner: ownerWithMFA() });
          if (path === "/api/v1/auth/me")
            return jsonResponse({
              owner: ownerWithMFA(),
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
            recoveryRequests++;
            if (recoveryRequests === 1)
              return jsonResponse(
                {
                  error: {
                    code: "recent_auth_required",
                    message: "Recent authentication required",
                  },
                },
                403,
              );
            return jsonResponse({
              owner: ownerWithMFA(10),
              recovery_codes: ["new-alpha", "new-bravo"],
            });
          }
          if (path === "/api/v1/auth/fresh" && init?.method === "POST")
            return {
              ok: freshOK,
              status: freshOK ? 200 : 401,
              json: () => delayedFreshBody,
            };
        }),
      );
      render(<App />);
      fireEvent.click(await screen.findByRole("button", { name: /Settings/ }));
      showMFASettings();
      fireEvent.click(
        await screen.findByRole("button", {
          name: "Generate new recovery codes",
        }),
      );
      const fresh = await screen.findByRole("dialog", {
        name: "Confirm this sensitive action",
      });
      fireEvent.change(within(fresh).getByLabelText("Password"), {
        target: { value: "correct horse battery staple" },
      });
      fireEvent.change(within(fresh).getByLabelText("Authentication code"), {
        target: { value: "123456" },
      });
      fireEvent.click(within(fresh).getByRole("button", { name: "Continue" }));
      expect(
        await within(fresh).findByRole("button", { name: "Verifying…" }),
      ).toBeDisabled();
      expect(within(fresh).getByRole("button", { name: "Cancel" })).toBeDisabled();
      await act(async () => window.dispatchEvent(new Event("pandbox-session-lost")));

      fireEvent.change(await screen.findByLabelText("Username"), { target: { value: "owner" } });
      fireEvent.change(screen.getByLabelText("Password"), { target: { value: "demo-password" } });
      fireEvent.click(screen.getByRole("button", { name: "Sign in" }));
      fireEvent.click(await screen.findByRole("button", { name: /Settings/ }));
      showMFASettings();

      fireEvent.click(
        await screen.findByRole("button", {
          name: "Generate new recovery codes",
        }),
      );
      const recovery = await screen.findByRole("dialog", {
        name: "Save your recovery codes",
      });
      await waitFor(() => expect(within(recovery).getByText("new-alpha")).toBeVisible());
      releaseFreshBody(freshBody);
      await new Promise((resolve) => setTimeout(resolve, 0));
      expect(
        within(
          screen.getByRole("dialog", { name: "Save your recovery codes" }),
        ).getByText("new-alpha"),
      ).toBeVisible();
      expect(
        screen.queryByText("Stale fresh-auth error"),
      ).not.toBeInTheDocument();
      expect(recoveryRequests).toBe(2);
    },
  );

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
    fireEvent.click(within(createDialog).getByText("Terminal"));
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

  it.each(["http", "transport", "timeout"])("keeps one frozen creation identity after a lost %s response", async (failure) => {
    const keys: string[] = [];
    const operations: string[] = [];
    const events: any[] = [];
    let timeoutRequest: (() => void) | undefined;
    const setTimeout = window.setTimeout.bind(window);
    vi.spyOn(window, "setTimeout").mockImplementation(((callback: () => void, delay?: number) => {
      if (delay === 10_000) timeoutRequest = callback;
      return setTimeout(callback, delay);
    }) as typeof window.setTimeout);
    let attempt = 0;
    vi.stubGlobal(
      "fetch",
      authenticatedFetch(async (path, init) => {
        if (path === "/api/v1/diagnostics/codex-connection") {
          events.push(...JSON.parse(String(init?.body)).events);
          return jsonResponse(undefined, 204);
        }
        if (path === "/v1/sessions" && init?.method === "POST") {
          keys.push(
            (init.headers as Record<string, string>)["Idempotency-Key"],
          );
          operations.push(JSON.parse(String(init.body)).initial_terminal.operation_id);
          attempt++;
          if (attempt === 1 && failure === "transport") throw new TypeError("Private network failure detail");
          if (attempt === 1 && failure === "timeout")
            return new Promise((_resolve, reject) => init.signal!.addEventListener("abort", () => reject(init.signal!.reason), {once: true}));
          if (attempt === 1)
            return jsonResponse(
              { error: { code: "temporary", message: "Response was lost" } },
              503,
            );
          const body = JSON.parse(String(init.body));
          return jsonResponse(
            {
              session: {
                id: "bbbbbbbbbbbbbbbbbbbbbbbb",
                status: "provisioning",
                capabilities: [],
                tools: [],
                initial_terminal: body.initial_terminal,
                created_at: new Date().toISOString(),
              },
            },
            202,
          );
        }
      }),
    );
    render(<App />);
    fireEvent.click(await screen.findByRole("button", { name: /New session/ }));
    const createDialog = await screen.findByRole("dialog", {
      name: "New sandbox",
    });
    fireEvent.click(within(createDialog).getByText("Terminal"));
    fireEvent.click(
      within(createDialog).getByRole("button", { name: "Create sandbox" }),
    );
    if (failure === "timeout") {
      await waitFor(() => expect(keys).toHaveLength(1));
      act(() => timeoutRequest!());
    }
    expect(await screen.findByText("Checking creation status…")).toBeVisible();
    expect(events.filter(e => e.event === "creation_accepted")).toEqual([]);
    await flushDiagnosticBatch();
    if (failure !== "http") expect(events).toContainEqual(expect.objectContaining({event: "action_result", operation_id: operations[0], outcome: failure === "timeout" ? "timeout" : "transport_error"}));
    await vi.waitFor(() => expect(keys).toHaveLength(2), { timeout: 3_000 });
    expect(keys[0]).toBeTruthy();
    expect(keys[1]).toBe(keys[0]);
    expect(operations[1]).toBe(operations[0]);
    await waitFor(() => expect(loadPending("owner")).toMatchObject({state: "accepted", key: keys[0], initialOperation: operations[0], sessionId: "bbbbbbbbbbbbbbbbbbbbbbbb"}));
    await flushDiagnosticBatch();
    expect(events).toContainEqual(expect.objectContaining({event: "creation_accepted", operation_id: operations[0], sandbox_id: "bbbbbbbbbbbbbbbbbbbbbbbb", acceptance_source: "http", outcome: "accepted"}));
    expect(
      screen.queryByRole("dialog", { name: "New sandbox" }),
    ).not.toBeInTheDocument();
  });

  it("replays the same headless creation after a lost reply and reload", async () => {
    const requests: { key: string | null; body: BodyInit | null | undefined }[] = [];
    const sandboxes = new Map<string, { session_id: string; id: string }>();
    const session = { id: "bbbbbbbbbbbbbbbbbbbbbbbb", title: "Recovered API session", status: "ready", launch_mode: "headless",
      capabilities: ["codex"], created_at: new Date().toISOString() };
    const kind = { kind: "codex", model: "gpt-fixture", effort: "low" };
    vi.stubGlobal("fetch", authenticatedFetch(async (path, init) => {
      if (path === "/api/v1/integrations") return jsonResponse({ integrations: { gitlab: false, codex_connection: {
        can_launch: true, state: "connected", generation: "fixture", revision: 1, fresh_for_ms: 120_000,
      } } });
      if (path === "/v1/agents") return jsonResponse({ agents: { codex: { can_launch: true, label: "Codex",
        models: [{ id: kind.model, label: "Fixture", supports_effort: true }], efforts: [{ id: kind.effort, label: "Low" }] } } });
      if (path === "/v1/conversations" && init?.method === "POST") {
        const key = new Headers(init.headers).get("Idempotency-Key");
        requests.push({ key, body: init.body });
        if (!key) throw new Error("Missing key");
        if (!sandboxes.has(key)) {
          sandboxes.set(key, { session_id: session.id, id: "conversation" });
          throw new TypeError("Accepted response was lost");
        }
        return jsonResponse({ conversation: sandboxes.get(key) }, 202);
      }
      if (path === `/v1/sessions/${session.id}`) return jsonResponse({ session });
      if (path === `/v1/sessions/${session.id}/conversations`) return jsonResponse({ current: null, conversations: [] });
    }));
    const beforeReload = render(<App />);
    fireEvent.click(await screen.findByRole("button", { name: /New session/ }));
    const dialog = await screen.findByRole("dialog", { name: "New sandbox" });
    expect(await within(dialog).findByRole("combobox", { name: "Model" })).toBeVisible();
    fireEvent.click(within(dialog).getByRole("button", { name: "Create sandbox" }));
    await screen.findByText("Checking creation status…");
    expect(loadPending("owner")).toMatchObject({ key: requests[0].key, headless: kind, requestDispatched: true });
    beforeReload.unmount();

    render(<App />);
    expect(await screen.findByRole("heading", { name: session.title })).toBeVisible();
    expect(requests).toHaveLength(2);
    expect(requests[1]).toEqual(requests[0]);
    expect(JSON.parse(String(requests[0].body))).toMatchObject({
      profile_id: "default", participants: [{ role: "primary", agent: kind }],
    });
    expect(vi.mocked(fetch).mock.calls.filter(([path, init]) => path === "/v1/sessions" && init?.method === "POST")).toHaveLength(0);
    expect(sandboxes.size).toBe(1);
    expect(loadPending("owner")).toBeNull();
  });

  it("correlates workspace acceptance before the POST reply with local cancellation", async () => {
    const events: any[] = [];
    let submission: any;
    let signal: AbortSignal | undefined;
    vi.stubGlobal("fetch", authenticatedFetch(async (path, init) => {
      if (path === "/api/v1/diagnostics/codex-connection") {
        events.push(...JSON.parse(String(init?.body)).events);
        return jsonResponse(undefined, 204);
      }
      if (path === "/v1/sessions" && init?.method === "POST") {
        submission = JSON.parse(String(init.body));
        signal = init.signal!;
        return new Promise((_resolve, reject) => signal!.addEventListener("abort", () => reject(new DOMException("Local cancellation", "AbortError")), {once: true}));
      }
    }));
    render(<App />);
    fireEvent.click(await screen.findByRole("button", { name: /New session/ }));
    const dialog = await screen.findByRole("dialog", { name: "New sandbox" });
    fireEvent.click(within(dialog).getByText("Terminal"));
    fireEvent.click(within(dialog).getByRole("button", { name: "Create sandbox" }));
    await waitFor(() => expect(submission).toBeDefined());
    expect(signal?.aborted).toBe(false);
    const accepted = {id: "a25b75ed130bd28d3c6e8208", status: "provisioning", capabilities: [], initial_terminal: submission.initial_terminal, created_at: new Date().toISOString()};
    act(() => (globalThis as any).__emitWorkspaceSessions([accepted]));
    await waitFor(() => expect(signal?.aborted).toBe(true));
    await flushDiagnosticBatch();
    await waitFor(() => expect(events).toContainEqual(expect.objectContaining({event: "action_result", endpoint_category: "sandbox_creation", outcome: "canceled", cancellation_reason: "workspace_accepted", operation_id: submission.initial_terminal.operation_id})));
    expect(events).toContainEqual(expect.objectContaining({event: "creation_accepted", acceptance_source: "workspace", operation_id: submission.initial_terminal.operation_id, sandbox_id: accepted.id, outcome: "accepted"}));
    expect(events.filter(e => e.endpoint_category === "sandbox_creation" && e.outcome === "transport_error")).toEqual([]);
    expect(events).toContainEqual(expect.objectContaining({event: "action_request", outcome: "sent", operation_id: submission.initial_terminal.operation_id}));
    expect(events.findIndex(e => e.event === "creation_accepted")).toBeLessThan(events.findIndex(e => e.event === "action_result" && e.outcome === "canceled"));
    expect(vi.mocked(fetch).mock.calls.filter(([path, init]) => path === "/v1/sessions" && init?.method === "POST")).toHaveLength(1);
    expect(loadPending("owner")).toMatchObject({state: "accepted", sessionId: accepted.id, initialOperation: submission.initial_terminal.operation_id});
    expect(screen.getByRole("progressbar", {name: "Sandbox creation progress"})).toBeVisible();
  });

  it("recovers accepted creation from inventory without waiting for a lost POST response", async () => {
    const operation = "initial-lost-response";
    savePending("owner", {
      owner: "owner",
      key: "create-lost-response",
      initialOperation: operation,
      draft: { repository: "", launch: "terminal", profile: { id: "default", revision: 1 }, agentFullAccess: false },
      state: "checking",
    });
    const accepted = {
      id: "accepted-from-inventory",
      status: "provisioning",
      capabilities: [],
      tools: [],
      initial_terminal: {
        title: "Terminal",
        argv: ["/bin/bash", "-i"],
        working_dir: "/workspace/repo",
        environment: [],
        operation_id: operation,
      },
      created_at: new Date().toISOString(),
    };
    vi.stubGlobal(
      "fetch",
      authenticatedFetch(async (path, init) => {
        if (path === "/v1/sessions" && !init?.method)
          return jsonResponse({ sessions: [accepted] });
        if (path === "/v1/sessions" && init?.method === "POST")
          return new Promise(() => {});
        if (path.startsWith("/v1/sessions/accepted-from-inventory/terminals"))
          return jsonResponse({
            terminals: [],
            terminal_limit: 8,
            next_cursor: "",
          });
      }),
    );
    render(<App />);
    fireEvent.click(await screen.findByRole("button", { name: "Group by sandbox" }));
    expect(
      await screen.findByRole("button", { name: /^SANDBOX$/ }),
    ).toBeVisible();
    await vi.waitFor(() =>
      expect(
        screen.queryByRole("button", { name: /New sandboxCreating/ }),
      ).not.toBeInTheDocument(),
    );
  });

  it("does not let a late create response steal the selected Tab", async () => {
    let resolveCreate!: (value: unknown) => void;
    const delayed = new Promise((resolve) => {
      resolveCreate = resolve;
    });
    vi.stubGlobal(
      "fetch",
      authenticatedFetch(
        async (path, init) => {
          if (path === "/v1/sessions" && init?.method === "POST")
            return delayed;
        },
        [terminal("existing-tab", "Existing terminal")],
      ),
    );
    render(<App />);
    fireEvent.click(await screen.findByRole("button", { name: /New session/ }));
    const dialog = await screen.findByRole("dialog", { name: "New sandbox" });
    fireEvent.click(within(dialog).getByText("Terminal"));
    fireEvent.click(
      within(dialog).getByRole("button", { name: "Create sandbox" }),
    );
    fireEvent.click(
      await screen.findByRole("button", { name: /Existing terminal/ }),
    );
    expect(
      await screen.findByLabelText("Existing terminal terminal"),
    ).toBeVisible();
    resolveCreate(
      jsonResponse(
        {
          session: {
            id: "new-sandbox",
            status: "provisioning",
            capabilities: [],
            tools: [],
            created_at: new Date().toISOString(),
          },
        },
        202,
      ),
    );
    await vi.waitFor(() =>
      expect(screen.getByLabelText("Existing terminal terminal")).toBeVisible(),
    );
  });

  it("Cancel keeps its durable tracker until exact cleanup is confirmed", async () => {
    const operation = "initial-delete-creation";
    const pending = {
      owner: "owner",
      key: "delete-creation",
      initialOperation: operation,
      draft: { repository: "", launch: "terminal" as const, profile: { id: "default", revision: 1 }, agentFullAccess: false },
      state: "accepted" as const,
      sessionId: "creating-sandbox",
    };
    const creating = {
      id: pending.sessionId,
      status: "provisioning",
      capabilities: [],
      tools: [],
      initial_terminal: { operation_id: operation },
      created_at: new Date().toISOString(),
    };
    let deleted = false, cleaned = false;
    savePending("owner", pending);
    vi.stubGlobal(
      "fetch",
      authenticatedFetch(async (path, init) => {
        if (path === "/v1/sessions")
          return jsonResponse({ sessions: deleted ? [] : [creating] });
        if (path === `/v1/sessions/${creating.id}` && !init?.method)
          return jsonResponse({ session: {...creating, status: cleaned ? "deleted" : deleted ? "deleting" : "provisioning"} });
        if (path.startsWith(`/v1/sessions/${creating.id}/terminals`))
          return jsonResponse({
            terminals: [],
            terminal_limit: 8,
            next_cursor: "",
          });
        if (
          path === `/v1/sessions/${creating.id}?force=true` &&
          init?.method === "DELETE"
        ) {
          deleted = true;
          return jsonResponse(
            { session: { ...creating, status: "deleting" } },
            202,
          );
        }
      }),
    );
    render(<App />);
    fireEvent.click(
      await screen.findByRole("button", { name: "Cancel" }),
    );
    await vi.waitFor(() => expect(deleted).toBe(true));
    expect(loadPending("owner")?.cancelRequested).toBe(true);
    expect(await screen.findByRole("heading", {name:"Canceling…"})).toBeVisible();
    cleaned = true;
    await waitFor(() => {
      expect(loadPending("owner")).toBeNull();
      expect(screen.queryByText("Creating…")).not.toBeInTheDocument();
    }, {timeout:3000});
  });

  it("keeps Cancel when a late Create acknowledgement arrives and waits for cleanup", async () => {
    let accept!: (value: ReturnType<typeof jsonResponse>) => void;
    const acknowledgement = new Promise<ReturnType<typeof jsonResponse>>(resolve => {accept=resolve});
    let confirmCleanup!: (value: ReturnType<typeof jsonResponse>) => void;
    const cleanup = new Promise<ReturnType<typeof jsonResponse>>(resolve => {confirmCleanup=resolve});
    let key = '', body: any, deletes = 0;
    const accepted = {id:'late-accepted',status:'ready',ready_for_work:true,capabilities:[],created_at:new Date().toISOString()};
    vi.stubGlobal('fetch', authenticatedFetch(async (path, init) => {
      if (path === '/v1/sessions' && init?.method === 'POST') {key = new Headers(init.headers).get('Idempotency-Key')!;body=JSON.parse(init.body as string);return acknowledgement;}
      if (path === '/v1/sessions') return jsonResponse({sessions:[]});
      if (path === '/v1/sessions/late-accepted?force=true' && init?.method === 'DELETE') {deletes++;return jsonResponse({session:{...accepted,status:'deleting'}},202);}
      if (path === '/v1/sessions/late-accepted' && !init?.method) return cleanup;
      if (path.startsWith('/v1/sessions/late-accepted/terminals')) return jsonResponse({terminals:[],terminal_limit:8,next_cursor:''});
    }, []));
    render(<App/>);
    fireEvent.click(await screen.findByRole('button',{name:'New session'}));
    const dialog=await screen.findByRole('dialog',{name:'New sandbox'});
    fireEvent.click(within(dialog).getByText('Terminal',{exact:true}));
    fireEvent.click(within(dialog).getByRole('button',{name:'Create sandbox'}));
    await vi.waitFor(()=>expect(key).not.toBe(''));
    fireEvent.click(await screen.findByRole('button',{name:'Cancel'}));
    expect(loadPending('owner')).toMatchObject({key,cancelRequested:true,requestDispatched:true});
    expect(deletes).toBe(0);
    accept(jsonResponse({session:accepted},202));
    await vi.waitFor(()=>expect(deletes).toBe(1));
    expect(loadPending('owner')).toMatchObject({key,cancelRequested:true,sessionId:accepted.id});
    expect(screen.getByRole('heading',{name:'Canceling…'})).toBeVisible();
    expect(body).not.toHaveProperty('project_setup');
    confirmCleanup(jsonResponse({session:{...accepted,status:'deleted'}}));
    await vi.waitFor(()=>expect(loadPending('owner')).toBeNull());
  });

  it("retires accepted creation when another client deleted the Sandbox", async () => {
    const pending = {
      owner: "owner",
      key: "externally-deleted",
      initialOperation: "initial-externally-deleted",
      draft: { repository: "", launch: "terminal" as const, profile: { id: "default", revision: 1 }, agentFullAccess: false },
      state: "accepted" as const,
      sessionId: "deleted-sandbox",
    };
    savePending("owner", pending);
    vi.stubGlobal(
      "fetch",
      authenticatedFetch(async (path) => {
        if (path === "/v1/sessions") return jsonResponse({ sessions: [] });
        if (path === "/v1/sessions/deleted-sandbox")
          return jsonResponse({
            session: {
              id: "deleted-sandbox",
              status: "deleted",
              capabilities: [],
              tools: [],
              created_at: new Date().toISOString(),
            },
          });
      }),
    );
    render(<App />);
    await vi.waitFor(() => expect(loadPending("owner")).toBeNull());
    await vi.waitFor(() =>
      expect(screen.queryByText("Creating…")).not.toBeInTheDocument(),
    );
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

  it("applies pushed Codex metadata for a background Tab without attaching its terminal", async () => {
    let inventories = 0;
    const base = {
      ...terminal("background-codex", "Background Codex"),
      launch_kind: "codex" as const,
    };
    vi.stubGlobal(
      "fetch",
      authenticatedFetch(async (path) => {
        if (path === "/v1/sessions")
          return jsonResponse({
            sessions: [
              {
                id: "sandbox-1",
                status: "ready",
                capabilities: ["codex"],
                tools: [{ name: "codex", version: "0.153.1" }],
                created_at: new Date().toISOString(),
              },
            ],
          });
        if (path === "/v1/sessions/sandbox-1/terminals?include_closed=false") {
          inventories++;
          const activity = inventories === 1 ? "idle" : "working";
          return jsonResponse({
            terminals: [
              terminal("selected-terminal", "Selected terminal"),
              {
                ...base,
                agent: {
                  kind: "codex",
                  activity,
                  model: "gpt-5.1-codex",
                  effort: "high",
                  revision: inventories,
                  pending_input_count: 0,
                  observed_at: new Date().toISOString(),
                },
              },
            ],
            terminal_limit: 8,
            next_cursor: "",
          });
        }
      }),
    );
    render(<App />);
    expect(
      await screen.findByRole("button", { name: "Background Codex: Idle" }),
    ).toBeVisible();
    await act(async () => {
      (globalThis as any).__emitWorkspaceTerminal({
        ...base,
        agent: {
          kind: "codex",
          activity: "working",
          model: "gpt-5.1-codex",
          effort: "high",
          revision: 2,
          pending_input_count: 0,
          observed_at: new Date().toISOString(),
        },
      });
    });
    expect(
      await screen.findByRole(
        "button",
        { name: "Background Codex: Working" },
        { timeout: 2_500 },
      ),
    ).toBeVisible();
    expect(
      screen.queryByLabelText("Background Codex terminal"),
    ).not.toBeInTheDocument();
    expect(inventories).toBe(1);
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

  it("does not duplicate a Tab when its projection arrives before open returns", async () => {
    const opened = terminal("tab-b", "Terminal");
    vi.stubGlobal(
      "fetch",
      authenticatedFetch(async (path, init) => {
        if (
          path === "/v1/sessions/sandbox-1/terminals" &&
          init?.method === "POST"
        ) {
          (globalThis as any).__emitWorkspaceTerminal(opened);
          return jsonResponse({ terminal: opened }, 201);
        }
      }, [terminal("tab-a", "Codex")]),
    );
    render(<App />);
    fireEvent.click(await screen.findByRole("button", { name: "Group by sandbox" }));
    fireEvent.click(
      await screen.findByRole("button", { name: /^SANDBOX$/ }),
    );
    fireEvent.click(screen.getByRole("button", { name: /^Open tab$/ }));
    fireEvent.click(
      within(screen.getByRole("dialog", { name: "Open tab" })).getByRole(
        "button",
        { name: "Open Terminal" },
      ),
    );
    expect(await screen.findByLabelText("Terminal terminal")).toBeVisible();
    expect(
      screen.getAllByRole("button", { name: /^Terminal: Open$/ }),
    ).toHaveLength(1);
  });

  it("merges runtime projections without losing durable Tab metadata", async () => {
    vi.stubGlobal("__runtimeEvent", {
      id: "tab-a",
      session_id: "sandbox-1",
      generation: 1,
      state: "running",
      runtime_incarnation: "runtime",
      controller_epoch: 2,
      display_state: "live",
    });
    vi.stubGlobal(
      "fetch",
      authenticatedFetch(undefined, [terminal("tab-a", "Codex")]),
    );
    render(<App />);
    fireEvent.click(await screen.findByRole("button", { name: /Codex/ }));
    expect(await screen.findByRole("heading", { name: "Codex" })).toBeVisible();
  });

  it("keeps active Tabs visible and loads bounded history pages independently per sandbox", async () => {
    const healthy = {
      id: "sandbox-1",
      status: "ready",
      capabilities: [],
      tools: [],
      created_at: new Date().toISOString(),
    };
    const failed = { ...healthy, id: "sandbox-bad", status: "failed" };
    const history = Array.from({ length: 50 }, (_, index) => ({
      ...terminal(`ended-${index}`, `Ended ${index}`),
      state: "ended",
    }));
    vi.stubGlobal(
      "fetch",
      authenticatedFetch(async (path) => {
        if (path === "/v1/sessions")
          return jsonResponse({ sessions: [healthy, failed] });
        if (path.startsWith("/v1/sessions/sandbox-bad/terminals"))
          return jsonResponse({ error: { message: "Unavailable" } }, 503);
        if (path.includes("cursor=ended-49"))
          return jsonResponse({
            terminals: [
              { ...terminal("older", "Older terminal"), state: "ended" },
            ],
            terminal_limit: 8,
            next_cursor: "",
          });
        if (path.startsWith("/v1/sessions/sandbox-1/terminals"))
          return jsonResponse({
            terminals: [terminal("live", "Live terminal"), ...history],
            terminal_limit: 8,
            next_cursor: "ended-49",
          });
      }),
    );
    render(<App />);
    const sessions = within(await screen.findByRole("navigation", { name: "Sessions" }));
    // Text waits: each role query walks 50 more Tab buttons on every
    // attempt. Role and name are asserted once the Tab exists.
    await sessions.findByText("Live terminal");
    expect(sessions.getByRole("button", { name: /Live terminal/ })).toBeVisible();
    fireEvent.click(screen.getByRole("button", { name: "Group by sandbox" }));
    fireEvent.click(screen.getByRole("button", { name: "Load more tabs" }));
    await sessions.findByText("Older terminal");
    expect(sessions.getByRole("button", { name: /Older terminal/ })).toBeVisible();
  });

  it("treats a legacy null Tab collection as empty without hiding healthy Sandboxes", async () => {
    vi.stubGlobal(
      "fetch",
      authenticatedFetch(async (path) => {
        if (path === "/v1/sessions")
          return jsonResponse({
            sessions: [
              {
                id: "sandbox-empty",
                status: "failed",
                capabilities: [],
                tools: [],
                created_at: new Date().toISOString(),
              },
              {
                id: "sandbox-1",
                status: "ready",
                capabilities: [],
                tools: [],
                created_at: new Date().toISOString(),
              },
            ],
          });
        if (path.startsWith("/v1/sessions/sandbox-empty/terminals"))
          return jsonResponse({
            terminals: null,
            terminal_limit: 8,
            next_cursor: "",
          });
        if (path.startsWith("/v1/sessions/sandbox-1/terminals"))
          return jsonResponse({
            terminals: [terminal("healthy-tab", "Healthy terminal")],
            terminal_limit: 8,
            next_cursor: "",
          });
      }),
    );
    render(<App />);
    expect(
      await screen.findByRole("button", { name: /Healthy terminal/ }),
    ).toBeVisible();
  });

  it("recovers a transient Tab source failure through the Workspace stream", async () => {
    let attempts = 0;
    vi.stubGlobal(
      "fetch",
      authenticatedFetch(async (path) => {
        if (path === "/v1/sessions")
          return jsonResponse({
            sessions: [
              {
                id: "sandbox-1",
                status: "ready",
                capabilities: [],
                tools: [],
                created_at: new Date().toISOString(),
              },
            ],
          });
        if (path.startsWith("/v1/sessions/sandbox-1/terminals")) {
          attempts++;
          if (attempts === 1)
            return jsonResponse(
              { error: { message: "Agent is restarting" } },
              503,
            );
          return jsonResponse({
            terminals: [terminal("recovered-tab", "Recovered terminal")],
            terminal_limit: 8,
            next_cursor: "",
          });
        }
      }),
    );
    render(<App />);
    fireEvent.click(await screen.findByRole("button", { name: "Group by sandbox" }));
    await screen.findByRole("button", { name: /^SANDBOX$/ });
    await act(async () => {
      (globalThis as any).__emitWorkspaceTerminal(
        terminal("recovered-tab", "Recovered terminal"),
      );
    });
    await vi.waitFor(
      () =>
        expect(
          screen.getAllByRole("button", { name: /Recovered terminal/ })[0],
        ).toBeVisible(),
      { timeout: 3_000 },
    );
    expect(attempts).toBe(1);
  });

  it("publishes healthy sandbox Tabs without waiting for a neighboring hung request", async () => {
    const ready = {
      id: "sandbox-1",
      status: "ready",
      capabilities: [],
      tools: [],
      created_at: new Date().toISOString(),
    };
    let release!: (value: unknown) => void;
    const blocked = new Promise((resolve) => {
      release = resolve;
    });
    vi.stubGlobal(
      "fetch",
      authenticatedFetch(
        async (path) => {
          if (path === "/v1/sessions")
            return jsonResponse({
              sessions: [ready, { ...ready, id: "sandbox-slow" }],
            });
          if (path.startsWith("/v1/sessions/sandbox-slow/terminals"))
            return blocked;
        },
        [terminal("healthy-immediate", "Healthy immediate")],
      ),
    );
    render(<App />);
    try {
      expect(
        await screen.findByRole("button", { name: /Healthy immediate/ }),
      ).toBeVisible();
    } finally {
      release(
        jsonResponse({ terminals: [], terminal_limit: 8, next_cursor: "" }),
      );
    }
  });

  it("shows the delayed cleanup result from Workspace immediately without a terminal refresh", async () => {
    const original = terminal("delayed-cleanup", "Delayed cleanup");
    const sibling = terminal("cleanup-sibling", "Keep sibling");
    const stoppedAt = new Date().toISOString();
    const stopping = { ...original, state: "stopping", close_operation_id: "close-delayed", stop_requested_at: stoppedAt };
    let closed = false;
    let refreshes = 0;
    vi.stubGlobal("confirm", vi.fn(() => true));
    vi.stubGlobal("fetch", authenticatedFetch(async (path, init) => {
      if (path === "/v1/terminals/delayed-cleanup" && init?.method === "DELETE") {
        closed = true;
        return jsonResponse({ terminal: stopping }, 202);
      }
      if (closed && (path.startsWith("/v1/sessions/sandbox-1/terminals") || path === "/v1/terminals/delayed-cleanup")) {
        refreshes++;
        throw new Error("cleanup result must come from Workspace");
      }
    }, [original, sibling]));
    render(<App />);
    fireEvent.click(await screen.findByRole("button", { name: /Delayed cleanup/ }));
    fireEvent.click(await screen.findByRole("button", { name: "Close tab" }));
    await screen.findByRole("button", { name: "Closing…" });
    act(() => (globalThis as any).__emitWorkspaceTerminal({ ...stopping, observation_managed: true, cleanup_status: "unconfirmed", cleanup_reason: "cgroup_populated" }));
    await screen.findByRole("button", { name: "Cleanup unconfirmed" });
    expect(screen.getByRole("button", { name: "Force close" })).toBeEnabled();
    expect(refreshes).toBe(0);
    act(() => (globalThis as any).__emitWorkspaceTerminal({ ...stopping, state: "ended", closed_at: new Date().toISOString() }));
    await waitFor(() => expect(screen.queryByRole("button", { name: /Delayed cleanup/ })).not.toBeInTheDocument());
    expect(screen.getByRole("button", { name: "Keep sibling: Open" })).toBeVisible();
    expect(refreshes).toBe(0);
  });

  it("force closes a stopping tab after reload without deleting its sandbox or sibling",async()=>{
    const original={...terminal("stuck-tab","Stuck Claude"),state:"stopping",close_operation_id:"original-close",cleanup_status:"unconfirmed"};
    const sibling=terminal("sibling-tab","Keep sibling");
    const deletes:string[]=[];
    vi.stubGlobal("confirm",vi.fn(()=>true));
    vi.stubGlobal("fetch",authenticatedFetch(async(path,init)=>{
      if(init?.method==="DELETE"){
        deletes.push(path);
        if(path==="/v1/terminals/stuck-tab?force=true")return jsonResponse({terminal:{...original,state:"ended",cleanup_status:"confirmed",closed_at:new Date().toISOString()}});
        throw new Error("unexpected deletion "+path);
      }
    },[original,sibling]));
    render(<App/>);
    fireEvent.click(await screen.findByRole("button",{name:/Stuck Claude/}));
    fireEvent.click(await screen.findByRole("button",{name:"Force close"}));
    await waitFor(()=>expect(screen.queryByRole("button",{name:/Stuck Claude/})).not.toBeInTheDocument());
    expect(deletes).toEqual(["/v1/terminals/stuck-tab?force=true"]);
    expect(screen.getByRole("button",{name:"Keep sibling: Open"})).toBeVisible();
  });

  it("removes an asynchronously closed Tab when the Workspace owner publishes its tombstone", async () => {
    const original = terminal("close-async", "Async terminal");
    let closing = false;
    let listAfterClose = 0;
    vi.stubGlobal(
      "confirm",
      vi.fn(() => true),
    );
    vi.stubGlobal(
      "fetch",
      authenticatedFetch(
        async (path, init) => {
          if (
            path === "/v1/terminals/close-async" &&
            init?.method === "DELETE"
          ) {
            closing = true;
            return jsonResponse(
              {
                terminal: {
                  ...original,
                  state: "stopping",
                  close_operation_id: "close-operation",
                },
              },
              202,
            );
          }
          if (closing && path.startsWith("/v1/sessions/sandbox-1/terminals")) {
            listAfterClose++;
            return listAfterClose === 1
              ? jsonResponse({
                  terminals: [
                    {
                      ...original,
                      state: "ended",
                      close_operation_id: "close-operation",
                    },
                  ],
                  terminal_limit: 8,
                  next_cursor: "",
                })
              : jsonResponse({
                  terminals: [],
                  terminal_limit: 8,
                  next_cursor: "",
                });
          }
        },
        [original],
      ),
    );
    render(<App />);
    fireEvent.click(
      await screen.findByRole("button", { name: /Async terminal/ }),
    );
    fireEvent.click(await screen.findByRole("button", { name: "Close tab" }));
    await screen.findByRole("button", { name: "Closing…" });
    (globalThis as any).__emitRuntime?.({
      id: original.id,
      session_id: "sandbox-1",
      generation: 1,
      state: "ended",
      display_state: "live",
      runtime_incarnation: "runtime",
    });
    await act(async () => {
      (globalThis as any).__emitWorkspaceTerminal(null, original.id);
    });
    await vi.waitFor(
      () =>
        expect(
          screen.queryByRole("button", { name: /Async terminal/ }),
        ).not.toBeInTheDocument(),
      { timeout: 4_000 },
    );
    expect(listAfterClose).toBe(0);
  });

  it("does not start a second Tab inventory request while a close is pending", async () => {
    const original = terminal("close-slow-poll", "Slow close");
    let closing = false;
    let started = 0;
    vi.stubGlobal(
      "confirm",
      vi.fn(() => true),
    );
    vi.stubGlobal(
      "fetch",
      authenticatedFetch(
        async (path, init) => {
          if (
            path === "/v1/terminals/close-slow-poll" &&
            init?.method === "DELETE"
          ) {
            closing = true;
            return jsonResponse(
              {
                terminal: {
                  ...original,
                  state: "stopping",
                  close_operation_id: "slow-close-operation",
                },
              },
              202,
            );
          }
          if (closing && path.startsWith("/v1/sessions/sandbox-1/terminals")) {
            started++;
            return jsonResponse({
              terminals: [],
              terminal_limit: 8,
              next_cursor: "",
            });
          }
        },
        [original],
      ),
    );
    render(<App />);
    fireEvent.click(await screen.findByRole("button", { name: /Slow close/ }));
    fireEvent.click(await screen.findByRole("button", { name: "Close tab" }));
    await screen.findByRole("button", { name: "Closing…" });
    await new Promise((resolve) => setTimeout(resolve, 1_500));
    expect(started).toBe(0);
    await act(async () => {
      (globalThis as any).__emitWorkspaceTerminal(null, original.id);
    });
    expect(
      screen.queryByRole("button", { name: /Slow close/ }),
    ).not.toBeInTheDocument();
  });

  it("does not use per-sandbox REST retries after Workspace bootstrap", async () => {
    let attempts = 0;
    vi.stubGlobal(
      "fetch",
      authenticatedFetch(
        async (path, init) => {
          if (!path.startsWith("/v1/sessions/sandbox-1/terminals")) return;
          attempts++;
          return jsonResponse({
            terminals: [terminal("seed", "Seed")],
            terminal_limit: 8,
            next_cursor: "",
          });
        },
        [terminal("seed", "Seed")],
      ),
    );
    render(<App />);
    expect(await screen.findByRole("button", { name: /Seed/ })).toBeVisible();
    await new Promise((resolve) => setTimeout(resolve, 1_500));
    expect(attempts).toBe(1);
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

it("orders durable titles independently from runtime snapshots", () => {
  const original = terminal("tab-title-order", "Original") as any;
  const renamed = { ...original, title: "Renamed", title_revision: 2, title_updated_at: "2026-09-24T01:00:00Z" };
  const staleWorkspace = { ...original, title: "Older", title_revision: 1, title_updated_at: "2026-09-24T02:00:00Z" };
  expect(mergeTerminalResource(original, renamed, "workspace").title).toBe("Renamed");
  expect(mergeTerminalResource(renamed, staleWorkspace, "workspace").title).toBe("Renamed");
  expect(mergeTerminalResource(renamed, { ...original, title: "Runtime old" }, "runtime").title).toBe("Renamed");
});

it("preserves the restart failure stage when an earlier terminal state arrives", () => {
  const starting = {
    ...terminal("interrupted-open", "Terminal"), state: "starting" as const, display_state: "restoring" as const,
  };
  const ended = {
    ...starting, state: "ended" as const,
    end_reason: "start_failed", start_failure_stage: "manager_restart",
  };

  for (const source of ["workspace", "runtime"] as const) {
    expect(mergeTerminalResource(ended, starting, source)).toMatchObject({
      state: "ended", end_reason: "start_failed", start_failure_stage: "manager_restart",
    });
  }
});

it("preserves API recaps across runtime frames and clears them on conversation changes", () => {
  const original = {
    ...terminal("tab-recap", "Codex"),
    agent: { revision: 1 },
    recap: { summary: "Add session recaps", updated_at: "2026-10-26T01:00:00Z" },
  } as any;
  const { recap: _, ...runtime } = original;
  expect(mergeTerminalResource(original, runtime, "runtime").recap).toEqual(original.recap);
  expect(mergeTerminalResource(original, runtime, "workspace").recap).toBeUndefined();
  const rebound = { ...runtime, agent: { revision: 2 } };
  expect(mergeTerminalResource(original, rebound, "workspace").recap).toBeUndefined();
  const current = { ...rebound, recap: { ...original.recap, summary: "Another task" } };
  expect(mergeTerminalResource(original, current, "workspace").recap).toEqual(current.recap);
});

it("orders recap clears independently from delayed rename and runtime responses", () => {
  const old = {
    ...terminal("recap-order", "Before rename"),
    agent: { revision: 1 }, title_revision: 1, recap_revision: 1,
    recap: { summary: "Previous conversation", updated_at: "2026-10-26T01:00:00Z" },
  } as any;
  const { recap: _, ...cleared } = old;
  const rebound = mergeTerminalResource(old, {
    ...cleared, agent: { revision: 2 }, recap_revision: 2,
  }, "workspace");
  const renamed = mergeTerminalResource(rebound, {
    ...old, title: "Renamed", title_revision: 2,
  }, "mutation");
  expect(renamed.title).toBe("Renamed");
  expect(renamed.agent?.revision).toBe(2);
  expect(renamed.recap).toBeUndefined();
  expect(renamed.recap_revision).toBe(2);
  const fresh = mergeTerminalResource(renamed, {
    ...rebound, recap_revision: 3,
    recap: { ...old.recap, summary: "New conversation" },
  }, "workspace");
  for (const source of ["mutation", "workspace", "runtime"] as const) {
    const delayed = mergeTerminalResource(fresh, cleared, source);
    expect(delayed.recap?.summary).toBe("New conversation");
    expect(delayed.recap_revision).toBe(3);
  }
});

it("uses the standard terminal for Codex sign-in and never copies its transcript into Settings", async () => {
  const ansiSentinel = "\u001b[31mDEVICE-CODE-SHOULD-STAY-IN-PTY\u001b[0m";
  let started = false;
  let canceled = false;
  const loginTerminal = {
    ...terminal("codex-login-generation", "Connect Codex"),
    session_id: "login-generation",
    purpose: "codex_login",
    target_generation: "generation",
  };
  const flow = () => ({
    id: "generation",
    status: canceled ? "canceled" : "waiting",
    stage: "device_login",
    output: ansiSentinel,
    terminal_id: loginTerminal.id,
    terminal: loginTerminal,
    created_at: new Date().toISOString(),
  });
  vi.stubGlobal(
    "fetch",
    authenticatedFetch(async (path, init) => {
      if (path === "/api/v1/integrations/codex/login/current")
        return started ? jsonResponse({ login: flow() }) : jsonResponse(undefined, 204);
      if (path === "/api/v1/integrations/codex/login" && init?.method === "POST") {
        started = true;
        return jsonResponse({ login: flow() }, 202);
      }
      if (path === "/api/v1/integrations/codex/login/generation" && init?.method === "DELETE") {
        canceled = true;
        (globalThis as any).__emitWorkspaceIntegrations?.({gitlab:false,codex_connection:{can_launch: false, state:"checking"},login:flow()});
        return jsonResponse(undefined, 202);
      }
      if (path === "/api/v1/integrations/codex/login/generation")
        return jsonResponse({ login: flow() });
    }),
  );
  render(<App />);
  fireEvent.click(await screen.findByRole("button", { name: /Settings/ }));
  fireEvent.click(screen.getByRole("tab", { name: "Integrations" }));
  fireEvent.click(await screen.findByRole("button", { name: "Connect Codex" }));
  await waitFor(() => expect(screen.getAllByLabelText("Codex sign-in terminal").some((element) => element.textContent === "terminal")).toBe(true));
  expect(screen.queryByRole("dialog", { name: "Connect Codex" })).not.toBeInTheDocument();
  expect(screen.queryByText(ansiSentinel)).not.toBeInTheDocument();
  fireEvent.click(screen.getByRole("button", { name: "Cancel sign-in" }));
  await waitFor(() => expect(screen.getByRole("heading", { name: "Settings" })).toBeVisible(), { timeout: 3_000 });
  expect(screen.queryByText(ansiSentinel)).not.toBeInTheDocument();
  expect(document.querySelector(".codex-login-view .xterm")).toBeNull();
});

it("keeps Codex sign-in running while ordinary workspace navigation changes the main view", async () => {
  let status = "waiting";
  const loginTerminal = {
    ...terminal("codex-login-navigation", "Connect Codex"),
    session_id: "login-generation",
    purpose: "codex_login",
    target_generation: "generation",
  };
  const flow = () => ({
    id: "generation",
    status,
    stage: status === "connected" ? "checking_connection" : "device_login",
    terminal_id: loginTerminal.id,
    terminal: loginTerminal,
    created_at: new Date().toISOString(),
  });
  vi.stubGlobal(
    "fetch",
    authenticatedFetch(async (path) => {
      if (path === "/api/v1/integrations")
        return jsonResponse({ integrations: { gitlab: false, codex_connection: {can_launch: false,  state: "checking" } } });
      if (path === "/api/v1/integrations/codex/login/current" || path === "/api/v1/integrations/codex/login/generation") {
        return jsonResponse({ login: flow() });
      }
    }, [terminal("work", "Work")]),
  );
  render(<App />);
  fireEvent.click(await screen.findByRole("button", { name: /Settings/ }));
  fireEvent.click(screen.getByRole("tab", { name: "Integrations" }));
  fireEvent.click(await screen.findByRole("button", { name: "Continue sign-in Codex" }));
  await waitFor(() => expect(screen.getAllByLabelText("Codex sign-in terminal").some((element) => element.textContent === "terminal")).toBe(true));

  fireEvent.click(screen.getByRole("button", { name: /^Work:/ }));
  expect(await screen.findByLabelText("Work terminal")).toBeVisible();
  expect(document.querySelector(".codex-login-view")).toBeNull();
  fireEvent.click(screen.getByRole("button", { name: /Settings/ }));
  expect(await screen.findByRole("tabpanel", { name: "Account" })).toBeVisible();
  fireEvent.click(screen.getByRole("tab", { name: "Integrations" }));
  fireEvent.click(screen.getByRole("button", { name: "Continue sign-in Codex" }));
  expect((await screen.findAllByLabelText("Codex sign-in terminal")).some((element) => element.textContent === "terminal")).toBe(true);

  fireEvent.click(screen.getByRole("button", { name: /Settings/ }));
  fireEvent.click(screen.getByRole("tab", { name: "Integrations" }));
  status = "connected";
  act(()=>(globalThis as any).__emitWorkspaceIntegrations({gitlab:false,codex_connection:{can_launch: true, state:"connected",fresh_for_ms:60_000},login:flow()}));
  await waitFor(() => {
    expect(screen.getByText("Connected", {exact: true})).toBeVisible();
    expect(screen.queryByRole("button", { name: "Continue sign-in Codex" })).not.toBeInTheDocument();
  });
  expect(screen.getByRole("heading", { name: "Settings" })).toBeVisible();
  expect(document.querySelector(".codex-login-view")).toBeNull();
});

it("displays a one-time service-token secret after fresh authentication", async () => {
  let posts = 0;
  let issuedBody: any;
  const records: any[] = [];
  vi.stubGlobal(
    "fetch",
    authenticatedFetch(async (path, init) => {
      if (path === "/api/v1/service-tokens" && init?.method === "POST") {
        posts++;
        if (posts === 1)
          return jsonResponse(
            {
              error: {
                code: "recent_auth_required",
                message: "Recent authentication required",
              },
            },
            403,
          );
        issuedBody = JSON.parse(String(init?.body));
        records.push({
          id: "fresh-token",
          name: "automation",
          scopes: ["sessions:read"],
          created_at: new Date().toISOString(),
        });
        return jsonResponse(
          { service_token: records[0], token: "one-time-secret" },
          201,
        );
      }
      if (path === "/api/v1/service-tokens")
        return jsonResponse({ service_tokens: records });
      if (path === "/api/v1/auth/fresh") return jsonResponse({});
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
  await waitFor(() =>
    expect(screen.getByText("Confirm this sensitive action")).toBeVisible(),
  );
  await waitFor(() => expect(screen.getByLabelText("Password")).toHaveFocus());
  fireEvent.change(screen.getByLabelText("Password"), {
    target: { value: "correct horse battery staple" },
  });
  fireEvent.click(screen.getByRole("button", { name: "Continue" }));
  expect(await screen.findByLabelText("Token secret")).toBeVisible();
  expect(screen.getByLabelText("Token secret")).toHaveValue("one-time-secret");
  expect(posts).toBe(2);
  expect(records).toHaveLength(1);
  expect(issuedBody).toEqual({ name: "automation", scopes: ["sessions:read"] });
});

it("cancels pending service-token issuance without retrying it", async () => {
  let posts = 0;
  vi.stubGlobal(
    "fetch",
    authenticatedFetch(async (path, init) => {
      if (path === "/api/v1/service-tokens" && init?.method === "POST") {
        posts++;
        return jsonResponse(
          {
            error: {
              code: "recent_auth_required",
              message: "Recent authentication required",
            },
          },
          403,
        );
      }
      if (path === "/api/v1/service-tokens")
        return jsonResponse({ service_tokens: [] });
    }),
  );
  render(<App />);
  fireEvent.click(await screen.findByRole("button", { name: /Settings/ }));
  fireEvent.click(screen.getByRole("tab", { name: "Integrations" }));
  fireEvent.click(await screen.findByRole("button", { name: "Create token" }));
  fireEvent.change(await screen.findByLabelText("Token name"), {
    target: { value: "canceled-token" },
  });
  fireEvent.click(within(screen.getByRole("dialog", { name: "Create token" })).getByRole("button", { name: "Create token" }));
  await waitFor(() =>
    expect(screen.getByText("Confirm this sensitive action")).toBeVisible(),
  );
  fireEvent.click(within(screen.getByRole("dialog", { name: "Confirm this sensitive action" })).getByRole("button", { name: "Cancel" }));
  expect(await screen.findByLabelText("Token name")).toHaveValue(
    "canceled-token",
  );
  expect(posts).toBe(1);
});

it("reports a service-token retry failure after fresh authentication", async () => {
  let posts = 0;
  vi.stubGlobal(
    "fetch",
    authenticatedFetch(async (path, init) => {
      if (path === "/api/v1/service-tokens" && init?.method === "POST") {
        posts++;
        if (posts === 1)
          return jsonResponse(
            {
              error: {
                code: "recent_auth_required",
                message: "Recent authentication required",
              },
            },
            403,
          );
        return jsonResponse(
          {
            error: {
              code: "write_failed",
              message: "Token could not be stored",
            },
          },
          503,
        );
      }
      if (path === "/api/v1/service-tokens")
        return jsonResponse({ service_tokens: [] });
      if (path === "/api/v1/auth/fresh") return jsonResponse({});
    }),
  );
  render(<App />);
  fireEvent.click(await screen.findByRole("button", { name: /Settings/ }));
  fireEvent.click(screen.getByRole("tab", { name: "Integrations" }));
  fireEvent.click(await screen.findByRole("button", { name: "Create token" }));
  fireEvent.change(await screen.findByLabelText("Token name"), {
    target: { value: "failed-token" },
  });
  fireEvent.click(within(screen.getByRole("dialog", { name: "Create token" })).getByRole("button", { name: "Create token" }));
  fireEvent.change(await screen.findByLabelText("Password"), {
    target: { value: "correct horse battery staple" },
  });
  fireEvent.click(screen.getByRole("button", { name: "Continue" }));
  expect(await screen.findByRole("alert")).toHaveTextContent(
    "Token could not be stored",
  );
  expect(posts).toBe(2);
});

it.each(["codex", "claude"])("preserves the %s status with a grey indicator during a network outage", async (provider) => {
  vi.useFakeTimers();
  vi.setSystemTime(new Date("2026-09-13T00:00:00Z"));
  let offline = false;
  const value = {
    ...terminal("background", "Background"),
    launch_kind: provider,
    agent: {
      kind: provider,
      activity: "working",
      model: "m",
      effort: "high",
      revision: 2,
      pending_input_count: 0,
      observed_at: new Date().toISOString(),
    },
  };
  vi.stubGlobal(
    "fetch",
    authenticatedFetch(
      async (path) => {
        if (offline) throw new Error("offline");
        if (path === "/v1/sessions/sandbox-1/terminals?include_closed=false")
          return jsonResponse({
            terminals: [value],
            terminal_limit: 8,
            next_cursor: "",
          });
      },
      [value],
    ),
  );
  try {
    render(<App />);
    await act(async () => {
      await vi.advanceTimersByTimeAsync(100);
    });
    expect(
      screen.getByRole("button", { name: "Background: Working" }),
    ).toBeVisible();
    offline = true;
    act(()=>(globalThis as any).__emitWorkspaceState("offline"));
    await act(async () => {
      await vi.advanceTimersByTimeAsync(12_000);
    });
    expect(
      screen.getByRole("button", { name: "Background: Working" }),
    ).toBeVisible();
    expect(screen.queryByText("Workspace reconnecting")).not.toBeInTheDocument();
    expect(screen.queryByText("Workspace updates are offline. Reconnecting…")).not.toBeInTheDocument();
    expect(within(screen.getByRole("button", { name: "Background: Working" })).getByRole("img", { name: "Working" })).toHaveClass("unknown");
  } finally {
    vi.useRealTimers();
  }
});

it("rejects an older runtime snapshot after a newer inventory snapshot", async () => {
  const value = {
    ...terminal("review", "Review"),
    launch_kind: "codex",
    agent: {
      kind: "codex",
      activity: "needs_input",
      model: "m",
      effort: "high",
      revision: 10,
      pending_input_count: 1,
      observed_at: new Date().toISOString(),
    },
  };
  vi.stubGlobal("fetch", authenticatedFetch(undefined, [value]));
  render(<App />);
  fireEvent.click(
    await screen.findByRole("button", { name: "Review: Needs input" }),
  );
  await screen.findByLabelText("Review terminal");
  await act(async () => {
    (globalThis as any).__emitRuntime({
      ...value,
      agent: {
        ...value.agent,
        activity: "working",
        revision: 9,
        pending_input_count: 0,
      },
    });
  });
  expect(
    screen.getByRole("button", { name: "Review: Needs input" }),
  ).toBeVisible();
});

it("does not reopen an ended Tab from a stale Workspace projection", async () => {
  const value = {
    ...terminal("race", "Race"),
    launch_kind: "codex",
    agent: {
      kind: "codex",
      activity: "working",
      model: "m",
      effort: "high",
      revision: 2,
      pending_input_count: 0,
      observed_at: new Date().toISOString(),
    },
  };
  vi.stubGlobal("fetch", authenticatedFetch(undefined, [value]));
  render(<App />);
  fireEvent.click(await screen.findByRole("button", { name: "Race: Working" }));
  await screen.findByLabelText("Race terminal");
  await act(async () => {
    (globalThis as any).__emitRuntime({
      ...value,
      state: "ended",
      agent: {
        ...value.agent,
        activity: "unknown",
        revision: 3,
        status_reason: "Codex exited",
      },
    });
  });
  expect(screen.getByText("Tab ended")).toBeVisible();
  await act(async () => {
    (globalThis as any).__emitWorkspaceTerminal(value);
  });
  expect(screen.queryByLabelText("Race terminal")).not.toBeInTheDocument();
  expect(screen.getByText("Tab ended")).toBeVisible();
});

it.each(["stopping", "blocked", "stopped"])(
  "shows retained %s truth without mounting the old Terminal",
  async (stage) => {
    const retained = {
      id: "retained", status: "incompatible", capabilities: [], tools: [],
      created_at: new Date().toISOString(),
      display_identity: { name: "old", color_key: "g01", palette_version: 1, background: "#d60000", foreground: "#ffffff" },
      incompatibility: {
        reason_code: "unsupported_contract",
        observed_runtime: { reason_code: "unsupported_contract", protocol: "pandbox.runtime.v1", contract: "obsolete", requirement: "pandbox.runtime.v1/process_spec_v1" },
        detected_at: new Date().toISOString(), stage,
        phase: stage === "stopped" ? "complete" : "stop_workspace", revision: 12,
        attempt: stage === "blocked" ? 3 : 0,
        blocked_reason: stage === "blocked" ? "permission_denied" : undefined,
        next_retry_at: stage === "blocked" ? "2030-01-01T00:00:00Z" : undefined,
      },
    };
    const requests: string[] = [];
    vi.stubGlobal("fetch", authenticatedFetch(async (path, init) => {
      requests.push(`${init?.method || "GET"} ${path}`);
      if (path === "/v1/sessions") return jsonResponse({ sessions: [retained] });
      if (path.includes("/terminals?")) return jsonResponse({ terminals: [], terminal_limit: 8, next_cursor: "" });
    }));
    render(<App />);
    expect(await screen.findByRole("heading", { name: "Unavailable after update" })).toBeVisible();
    if (stage === "stopping") expect(screen.getByText(/Stopping containers; data is not deleted/)).toBeVisible();
    if (stage === "blocked") {
      expect(screen.getByText(/Container stop is not confirmed/)).toBeVisible();
      expect(screen.getByText("Reason: permission_denied")).toBeVisible();
      expect(screen.getByText(/Next attempt/)).toBeVisible();
    }
    if (stage === "stopped") expect(screen.getByText(/Containers are stopped and data is preserved/)).toBeVisible();
    expect(screen.queryByText("terminal", { exact: true })).not.toBeInTheDocument();
    fireEvent.click(screen.getByRole("heading", { level: 1 }).querySelector('button')!);
    fireEvent.click(screen.getByRole("menuitem", { name: "Delete sandbox" }));
    const dialog = await screen.findByRole("dialog", { name: "Delete sandbox?" });
    fireEvent.click(within(dialog).getByRole("button", { name: "Cancel" }));
    expect(requests.some(item => item.startsWith("DELETE ") || item.includes("/close-check"))).toBe(false);
  },
);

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


it.each([{status:"ready",preparation:"running",stage:"project_preparation"},{status:"failed",preparation:"running",stage:"project_preparation"},{status:"ready",preparation:"succeeded",stage:"finishing_setup"}])("recovers unfinished creation with published context ($status runtime, $preparation preparation)", async ({status,preparation,stage}) => {
  const installing = {
    id: "sandbox-1", status, ready_for_work: false,
    runtime_reachable: true, capabilities: [], tools: [], created_at: "2026-10-07T01:00:00Z",
    initial_terminal: {operation_id: "install-initial", launch_kind: "terminal"},
    project_preparation: {state: preparation, phase: preparation === "running" ? "installing" : "complete", generation: 1, context_confirmed: true, feature_available: true},
    provisioning: {revision: 8, state: "running", stage, workspace_prepared: true, request_accepted: true},
  };
  const deletions: string[] = [];
  vi.stubGlobal("fetch", authenticatedFetch(async (path, init) => {
    if (path === "/v1/sessions") return jsonResponse({sessions: [installing]});
    if (path.startsWith("/v1/sessions/sandbox-1") && init?.method === "DELETE") {
      deletions.push(path); return jsonResponse({session: {...installing, status: "deleting"}}, 202);
    }
    if (path === "/v1/sessions/sandbox-1") return jsonResponse({session: installing});
  }));
  render(<App />);
  expect(await screen.findByRole("heading", {name: status === "failed" ? "Sandbox creation failed." : stage === "finishing_setup" ? "Finishing setup…" : "Installing project dependencies…"})).toBeVisible();
  expect(screen.getByRole("progressbar", {name: "Sandbox creation progress"})).toBeVisible();
  expect(screen.getByRole("button", {name: "Cancel"})).toBeEnabled();
  fireEvent.click(screen.getByRole("button", {name: "Cancel"}));
  await waitFor(() => expect(deletions).toEqual(["/v1/sessions/sandbox-1?force=true"]));
  expect(screen.queryByRole("dialog", {name: "Delete sandbox?"})).not.toBeInTheDocument();
});

it("confirms token issuance with only MFA and retains the secret after refresh and stale auth failures", async () => {
  let posts = 0;
  let reads = 0;
  let releaseOldRead!: (value: ReturnType<typeof jsonResponse>) => void;
  const oldRead = new Promise<ReturnType<typeof jsonResponse>>(resolve => { releaseOldRead = resolve; });
  const bodies: Array<{path: string; body: any}> = [];
  vi.stubGlobal("fetch", authenticatedFetch(async (path, init) => {
    if (path === "/api/v1/auth/me") return jsonResponse({ owner: { id: "owner", username: "owner", setup_state: "active" }, auth: { credential_type: "browser", mfa_enabled: true, mfa_required: false, token_action_until: new Date(Date.now() + 300_000).toISOString() } });
    if (path === "/api/v1/service-tokens" && init?.method !== "POST") {
      reads++;
      if (reads === 1) return oldRead;
      return jsonResponse({ error: { code: "unavailable", message: "List unavailable" } }, 503);
    }
    if (path === "/api/v1/service-tokens" && init?.method === "POST") {
      posts++; bodies.push({path, body: JSON.parse(String(init.body))});
      if (posts === 1) return jsonResponse({error: {code: "recent_auth_required", message: "Confirm token issuance"}}, 403);
      return jsonResponse({ service_token: {id: "issued", name: "v2", scopes: ["sessions:read"], created_at: new Date().toISOString()}, token: "durable-in-memory-secret" }, 201);
    }
    if (path === "/api/v1/auth/recheck") { bodies.push({path, body: JSON.parse(String(init?.body))}); return jsonResponse({}); }
  }));
  render(<App />);
  fireEvent.click(await screen.findByRole("button", {name: /Settings/}));
  fireEvent.click(screen.getByRole("tab", {name: "Integrations"}));
  fireEvent.click(await screen.findByRole("button", { name: "Create token" }));
  fireEvent.change(await screen.findByLabelText("Token name"), {target: {value: "v2"}});
  fireEvent.click(within(screen.getByRole("dialog", { name: "Create token" })).getByRole("button", { name: "Create token" }));
  const factor = await screen.findByLabelText("Authentication code");
  expect(screen.queryByLabelText("Password")).not.toBeInTheDocument();
  expect(screen.queryByRole("dialog", { name: "Create token" })).not.toBeInTheDocument();
  expect(posts).toBe(1);
  fireEvent.change(factor, {target: {value: "123456"}});
  fireEvent.click(screen.getByRole("button", {name: "Continue"}));
  expect(await screen.findByLabelText("Token secret")).toBeVisible();
  expect(screen.getByLabelText("Token secret")).toHaveValue("durable-in-memory-secret");
  await act(async () => releaseOldRead(jsonResponse({ error: {code: "mfa_required", message: "Old session"}}, 403)));
  // The renewed session resumes the mounted read; the accepted issuance then
  // refreshes the list once more so it can include the newly created token.
  await waitFor(() => expect(reads).toBe(3));
  expect(screen.getByText("Could not refresh tokens: List unavailable")).toBeVisible();
  expect(screen.getByLabelText("Token secret")).toBeVisible();
  expect(screen.getByLabelText("Token secret")).toHaveValue("durable-in-memory-secret");
  expect(screen.queryByText("Verify your identity")).not.toBeInTheDocument();
  expect(bodies.filter(value => value.path.includes("recheck"))).toEqual([{path: "/api/v1/auth/recheck", body: {code: "123456", recovery_code: ""}}]);
  expect(posts).toBe(2);
  expect(screen.getByText("v2")).toBeInTheDocument();
  fireEvent.click(screen.getByRole("button", {name: "I saved the token"}));
  expect(screen.queryByLabelText("Token secret")).not.toBeInTheDocument();
});






it("retains an accepted token secret through a genuine global MFA challenge", async () => {
  let issued = false;
  let confirmed = false;
  let posts = 0;
  vi.stubGlobal("fetch", authenticatedFetch(async (path, init) => {
    if (path === "/api/v1/auth/me") return jsonResponse({owner: {id: "owner", username: "owner", setup_state: "active"}, auth: {credential_type: "browser", mfa_enabled: true, mfa_required: false}});
    if (path === "/api/v1/service-tokens" && init?.method === "POST") { issued = true; posts++; return jsonResponse({service_token: {id: "issued", name: "retained", scopes: ["sessions:read"]}, token: "retained-secret"}, 201); }
    if (path === "/api/v1/service-tokens") return issued && !confirmed ? jsonResponse({error: {code: "mfa_required", message: "Confirm MFA"}}, 403) : jsonResponse({service_tokens: []});
    if (path === "/api/v1/auth/recheck") { confirmed = true; return jsonResponse({}); }
  }));
  render(<App />);
  fireEvent.click(await screen.findByRole("button", {name: /Settings/}));
  fireEvent.click(screen.getByRole("tab", {name: "Integrations"}));
  fireEvent.click(await screen.findByRole("button", { name: "Create token" }));
  fireEvent.change(await screen.findByLabelText("Token name"), {target: {value: "retained"}});
  fireEvent.click(within(screen.getByRole("dialog", { name: "Create token" })).getByRole("button", { name: "Create token" }));
  await screen.findByRole("main", {name: "Verify your identity"});
  expect(screen.queryByLabelText("Token secret")).not.toBeInTheDocument();
  expect(document.querySelector(".app-shell")?.closest("[inert]")).not.toBeNull();
  fireEvent.change(screen.getByLabelText("Authentication code"), {target: {value: "123456"}});
  fireEvent.click(screen.getByRole("button", {name: "Verify"}));
  await waitFor(() => expect(screen.queryByRole("main", {name: "Verify your identity"})).not.toBeInTheDocument());
  expect(screen.getByLabelText("Token secret")).toBeVisible();
  expect(screen.getByLabelText("Token secret")).toHaveValue("retained-secret");
  expect(posts).toBe(1);
});

it("reports Revoke failures and resumes exact-token revocation after global MFA", async () => {
  const tokens: any[] = [{id: "selected", name: "selected token", scopes: ["sessions:read"]}, {id: "other", name: "other token", scopes: ["sessions:read"]}];
  let attempts = 0;
  vi.stubGlobal("fetch", authenticatedFetch(async (path, init) => {
    if (path === "/api/v1/auth/me") return jsonResponse({owner: {id: "owner", username: "owner", setup_state: "active"}, auth: {credential_type: "browser", mfa_enabled: true, mfa_required: false}});
    if (path === "/api/v1/service-tokens") return jsonResponse({service_tokens: tokens});
    if (path === "/api/v1/service-tokens/selected" && init?.method === "DELETE") {
      attempts++;
      if (attempts === 1) return jsonResponse({error: {code: "unavailable", message: "Revocation unavailable"}}, 503);
      if (attempts === 2) return jsonResponse({error: {code: "mfa_required", message: "Confirm MFA"}}, 403);
      tokens[0].revoked_at = new Date().toISOString(); return new Response(null, {status: 204});
    }
    if (path === "/api/v1/auth/recheck") return jsonResponse({});
  }));
  render(<App />);
  fireEvent.click(await screen.findByRole("button", {name: /Settings/}));
  fireEvent.click(screen.getByRole("tab", {name: "Integrations"}));
  const row = (await screen.findByText("selected token")).closest(".token-row")!;
  fireEvent.click(within(row as HTMLElement).getByText("selected token"));
  fireEvent.click(within(row as HTMLElement).getByRole("button", {name: "Revoke"}));
  const confirmRevoke = () => within(screen.getByRole("dialog", {name: "Revoke token"})).getByRole("button", {name: "Revoke token"});
  fireEvent.click(confirmRevoke());
  await within(row as HTMLElement).findByText("Revocation unavailable");
  fireEvent.click(within(row as HTMLElement).getByRole("button", {name: "Revoke"}));
  fireEvent.click(confirmRevoke());
  await screen.findByRole("main", {name: "Verify your identity"});
  expect(screen.queryByLabelText("Password")).not.toBeInTheDocument();
  expect(within(row as HTMLElement).getByRole("button", {name: "Revoking…", hidden: true})).toBeDisabled();
  fireEvent.change(screen.getByLabelText("Authentication code"), {target: {value: "123456"}});
  act(() => {
    window.dispatchEvent(new CustomEvent("pandbox-auth-required"));
    window.dispatchEvent(new CustomEvent("pandbox-auth-required"));
  });
  expect(screen.getByLabelText("Authentication code")).toHaveValue("123456");
  expect(within(row as HTMLElement).getByRole("button", {name: "Revoking…", hidden: true})).toBeDisabled();
  fireEvent.click(screen.getByRole("button", {name: "Verify"}));
  await waitFor(() => expect(screen.queryByText("selected token")).not.toBeInTheDocument());
  expect(screen.getByText("other token")).toBeInTheDocument();
  expect(attempts).toBe(3);
});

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

it("logs an ignored Check connection response without changing workspace precedence", async () => {
  const events: any[] = [];
  const rest = {
    gitlab: true,
    codex_connection: {can_launch: true,
      state: "connected",
      generation: "aaaaaaaaaaaaaaaaaaaaaaaa",
      revision: 100,
      runtime_revision: 80,
      credential_revision: 1,
      fresh_for_ms: 120000,
    },
  };
  vi.stubGlobal(
    "fetch",
    authenticatedFetch(async (path, init) => {
      if (path === "/api/v1/diagnostics/codex-connection") {
        events.push(...JSON.parse(init!.body as string).events);
        return jsonResponse({}, 204);
      }
      if (path === "/api/v1/integrations")
        return jsonResponse({ integrations: rest });
    }),
  );
  render(<App />);
  fireEvent.click(await screen.findByRole("button", { name: /Settings/ }));
  fireEvent.click(screen.getByRole("tab", { name: "Integrations" }));
  await waitFor(() =>
    expect((globalThis as any).__emitWorkspaceIntegrations).toBeTypeOf(
      "function",
    ),
  );
  act(() =>
    (globalThis as any).__emitWorkspaceIntegrations({
      gitlab: true,
      codex_connection: {can_launch: false,
        state: "unavailable",
        reason: "owner_unavailable",
        generation: "aaaaaaaaaaaaaaaaaaaaaaaa",
        revision: 110,
        runtime_revision: 70,
        credential_revision: 1,
      },
    }),
  );
  const services = within(screen.getByRole("list", { name: "Service connections" }));
  expect(await services.findByText("Connection unavailable")).toBeVisible();
  fireEvent.click(screen.getByRole("button", {name: "Check connection Codex"}));
  await flushDiagnosticBatch();
  expect(events.map(event=>({event:event.event,revision:event.persisted_connection_revision,outcome:event.outcome}))).toContainEqual(expect.objectContaining({event:"integration_ignored",revision:100}));
  expect(services.getByText("Connection unavailable")).toBeVisible();
  expect(
    events.some(
      (event) =>
        event.event === "connection_check" && event.outcome === "clicked",
    ),
  ).toBe(true);
  expect(
    events.some(
      (event) =>
        event.event === "connection_check" && event.outcome === "completed",
    ),
  ).toBe(true);
});

it("shows the background Codex outage reason and clears it on recovery without Check", async () => {
  const healthy = {
    can_launch: true,
    state: "connected",
    generation: "aaaaaaaaaaaaaaaaaaaaaaaa",
    revision: 1,
    runtime_revision: 1,
    fresh_for_ms: 120_000,
  };
  const checks = vi.fn();
  vi.stubGlobal("fetch", authenticatedFetch(async (path) => {
    if (path === "/api/v1/integrations/codex/check") checks();
    if (path === "/api/v1/integrations")
      return jsonResponse({ integrations: { gitlab: true, codex_connection: healthy } });
  }));
  render(<App />);
  fireEvent.click(await screen.findByRole("button", { name: /Settings/ }));
  fireEvent.click(screen.getByRole("tab", { name: "Integrations" }));
  const card = within(screen.getByRole("heading", { name: "Codex" }).closest(".service-row")!);
  expect(await card.findByText("Connected")).toBeVisible();
  await waitFor(() => expect((globalThis as any).__emitWorkspaceIntegrations).toBeTypeOf("function"));
  const pushStatus = (codex_connection: Record<string, unknown>) => {
    act(() => (globalThis as any).__emitWorkspaceIntegrations({ gitlab: true, codex_connection }));
  };
  const failed = { ...healthy, can_launch: false, state: "unavailable", reason: "owner_unavailable", revision: 2 };
  pushStatus(failed);
  const reason = "Pandbox could not get status from the Codex connection owner.";
  expect(await card.findByTitle(reason)).toBeVisible();
  pushStatus({ ...failed, revision: 3 });
  expect(card.getByTitle(reason)).toBeVisible();
  expect(card.getByRole("button", {name: "Check connection Codex"})).toBeVisible();
  pushStatus({ ...healthy, revision: 4, runtime_revision: 2 });
  expect(await card.findByText("Connected")).toBeVisible();
  expect(card.queryByTitle(reason)).not.toBeInTheDocument();
  expect(checks).not.toHaveBeenCalled();
});

it("delivers recovery, blocked retry and a new connected instance without reloading or signing in", async () => {
  let checks = 0;
  const mutations: string[] = [];
  vi.stubGlobal("fetch", authenticatedFetch(async (path, init) => {
    if (init?.method && init.method !== "GET") mutations.push(`${init.method} ${path}`);
    if (path === "/api/v1/integrations/codex/check") { checks++; return jsonResponse({},202); }
    if (path === "/api/v1/integrations") return jsonResponse({integrations:{gitlab:true,codex_connection:{can_launch: false, state:"checking",reason:"owner_recovering",generation:"aaaaaaaaaaaaaaaaaaaaaaaa",revision:1}}});
  }));
  render(<App />);
  fireEvent.click(await screen.findByRole("button",{name:/Settings/}));
  fireEvent.click(screen.getByRole("tab", { name: "Integrations" }));
  expect(await screen.findByText("Restoring Codex connection")).toBeVisible();
  await waitFor(()=>expect((globalThis as any).__emitWorkspaceIntegrations).toBeTypeOf("function"));
  act(()=>(globalThis as any).__emitWorkspaceIntegrations({gitlab:true,codex_connection:{can_launch: false, state:"unavailable",reason:"owner_recovery_blocked",recovery_reason:"predecessor_stop_unconfirmed",generation:"aaaaaaaaaaaaaaaaaaaaaaaa",revision:2}}));
  expect(await screen.findByText("Codex recovery blocked")).toBeVisible();
  expect(screen.getByTitle("Reason: predecessor_stop_unconfirmed")).toBeVisible();
  fireEvent.click(screen.getByRole("button", {name: "Check connection Codex"}));
  await waitFor(()=>expect(checks).toBe(1));
  act(()=>(globalThis as any).__emitWorkspaceIntegrations({gitlab:true,codex_connection:{can_launch: true, state:"connected",generation:"aaaaaaaaaaaaaaaaaaaaaaaa",instance_id:"bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb",revision:3,runtime_revision:1,credential_revision:2,fresh_for_ms:120000}}));
  expect(await within(within(screen.getByRole("list", { name: "Service connections" })).getByRole("heading", { name: "Codex" }).closest(".service-row")!).findByText("Connected")).toBeVisible();
  expect(mutations.some(value=>value.includes("DELETE")||value.includes("/codex/login"))).toBe(false);
});
