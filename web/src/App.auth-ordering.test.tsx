// @vitest-environment jsdom
import "@testing-library/jest-dom/vitest";
import "./App.test.fixtures";
import { authenticatedFetch, jsonResponse } from "./App.test.fixtures";
import { act, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { expect, it, vi } from "vitest";
import { App } from "./App";
import { api } from "./api";

it("keeps a pending token action through a background 401 while MFA rotation is held", async () => {
  let posts = 0;
  let reads = 0;
  let rechecks = 0;
  let releaseOldRead!: (value: ReturnType<typeof jsonResponse>) => void;
  let releaseRecheck!: (value: ReturnType<typeof jsonResponse>) => void;
  let oldReadStarted = false;
  let recheckStarted = false;
  let background401Armed = false;
  const oldRead = new Promise<ReturnType<typeof jsonResponse>>(resolve => { releaseOldRead = resolve; });
  const recheck = new Promise<ReturnType<typeof jsonResponse>>(resolve => { releaseRecheck = resolve; });
  vi.stubGlobal("fetch", authenticatedFetch(async (path, init) => {
    if (path === "/api/v1/auth/me")
      return jsonResponse({
        owner: { id: "owner", username: "owner", setup_state: "active", mfa_enabled: true },
        auth: { credential_type: "browser", mfa_enabled: true, mfa_required: false, token_action_until: new Date(Date.now() + 10 * 60_000).toISOString() },
      });
    if (path === "/api/v1/service-tokens" && init?.method === "POST") {
      posts++;
      if (posts === 1) return jsonResponse({ error: { code: "recent_auth_required", message: "Confirm token issuance" } }, 403);
      return jsonResponse({ service_token: { id: "issued", name: "race-token", scopes: ["sessions:read"] }, token: "race-safe-copyable-secret" }, 201);
    }
    if (path === "/api/v1/service-tokens") {
      reads++;
      if (reads === 1) { oldReadStarted = true; return oldRead; }
      return jsonResponse({ service_tokens: [] });
    }
    if (path === "/api/v1/auth/recheck") {
      rechecks++;
      recheckStarted = true;
      return recheck;
    }
    if (path === "/api/v1/integrations" && background401Armed) {
      background401Armed = false;
      return jsonResponse({ error: { code: "unauthorized", message: "Old cookie" } }, 401);
    }
  }));

  render(<App />);
  fireEvent.click(await screen.findByRole("button", { name: /Settings/ }));
  fireEvent.click(screen.getByRole("tab", { name: "Integrations" }));
  await waitFor(() => expect(oldReadStarted).toBe(true));
  fireEvent.click(await screen.findByRole("button", { name: "Create token" }));
  fireEvent.change(await screen.findByLabelText("Token name"), { target: { value: "race-token" } });
  fireEvent.click(within(screen.getByRole("dialog", { name: "Create token" })).getByRole("button", { name: "Create token" }));
  const confirmation = await screen.findByRole("dialog", { name: "Confirm this sensitive action" });
  fireEvent.change(within(confirmation).getByLabelText("Authentication code"), { target: { value: "123456" } });
  fireEvent.click(within(confirmation).getByRole("button", { name: "Continue" }));
  await waitFor(() => expect(recheckStarted).toBe(true));

  background401Armed = true;
  await expect(api.integrations()).rejects.toMatchObject({ status: 401, code: "unauthorized" });
  expect(screen.queryByRole("heading", { name: "Sign in" })).not.toBeInTheDocument();

  await act(async () => releaseOldRead(jsonResponse({ error: { code: "unauthorized", message: "Old cookie" } }, 401)));
  expect(screen.getByRole("dialog", { name: "Confirm this sensitive action" })).toBeVisible();
  expect(screen.queryByRole("heading", { name: "Sign in" })).not.toBeInTheDocument();

  await act(async () => releaseRecheck(jsonResponse({})));
  expect(await screen.findByLabelText("Token secret")).toBeVisible();
  expect(screen.getByLabelText("Token secret")).toHaveValue("race-safe-copyable-secret");
  expect(posts).toBe(2);
  expect(rechecks).toBe(1);
  expect(reads).toBeGreaterThanOrEqual(2);
  fireEvent.click(screen.getByRole("button", { name: "I saved the token" }));
  expect(screen.queryByLabelText("Token secret")).not.toBeInTheDocument();
});

it("keeps token confirmation actionable when the factor is rejected", async () => {
  let posts = 0;
  let rechecks = 0;
  vi.stubGlobal("fetch", authenticatedFetch(async (path, init) => {
    if (path === "/api/v1/auth/me")
      return jsonResponse({ owner: { id: "owner", username: "owner", setup_state: "active", mfa_enabled: true }, auth: { credential_type: "browser", mfa_enabled: true, mfa_required: false } });
    if (path === "/api/v1/service-tokens" && init?.method === "POST") {
      posts++;
      return jsonResponse({ error: { code: "recent_auth_required", message: "Confirm token issuance" } }, 403);
    }
    if (path === "/api/v1/service-tokens") return jsonResponse({ service_tokens: [] });
    if (path === "/api/v1/auth/recheck") {
      rechecks++;
      return jsonResponse({ error: { code: "invalid_factor", message: "The verification code is invalid" } }, 401);
    }
  }));
  render(<App />);
  fireEvent.click(await screen.findByRole("button", { name: /Settings/ }));
  fireEvent.click(screen.getByRole("tab", { name: "Integrations" }));
  fireEvent.click(await screen.findByRole("button", { name: "Create token" }));
  fireEvent.change(await screen.findByLabelText("Token name"), { target: { value: "factor-retry" } });
  fireEvent.click(within(screen.getByRole("dialog", { name: "Create token" })).getByRole("button", { name: "Create token" }));
  const confirmation = await screen.findByRole("dialog", { name: "Confirm this sensitive action" });
  fireEvent.change(within(confirmation).getByLabelText("Authentication code"), { target: { value: "000000" } });
  fireEvent.click(within(confirmation).getByRole("button", { name: "Continue" }));
  expect(await screen.findByRole("alert")).toHaveTextContent("The verification code is invalid");
  expect(confirmation).toBeVisible();
  expect(screen.queryByRole("heading", { name: "Sign in" })).not.toBeInTheDocument();
  expect(posts).toBe(1);
  expect(rechecks).toBe(1);
});
