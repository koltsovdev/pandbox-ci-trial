// @vitest-environment jsdom
import "@testing-library/jest-dom/vitest";
import "./App.test.fixtures";
import { authenticatedFetch, jsonResponse } from "./App.test.fixtures";
import { act, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { expect, it, vi } from "vitest";
import { App } from "./App";

it("does not issue a token when the session expires during held MFA confirmation", async () => {
  let posts = 0;
  let releaseRecheck!: (value: ReturnType<typeof jsonResponse>) => void;
  let recheckStarted = false;
  const heldRecheck = new Promise<ReturnType<typeof jsonResponse>>(resolve => { releaseRecheck = resolve; });
  vi.stubGlobal("fetch", authenticatedFetch(async (path, init) => {
    if (path === "/api/v1/auth/me")
      return jsonResponse({ owner: { id: "owner", username: "owner", setup_state: "active", mfa_enabled: true }, auth: { credential_type: "browser", mfa_enabled: true, mfa_required: false } });
    if (path === "/api/v1/service-tokens" && init?.method === "POST") {
      posts++;
      return jsonResponse({ error: { code: "recent_auth_required", message: "Confirm token issuance" } }, 403);
    }
    if (path === "/api/v1/service-tokens") return jsonResponse({ service_tokens: [] });
    if (path === "/api/v1/auth/recheck") { recheckStarted = true; return heldRecheck; }
  }));
  render(<App />);
  fireEvent.click(await screen.findByRole("button", { name: /Settings/ }));
  fireEvent.click(screen.getByRole("tab", { name: "Integrations" }));
  fireEvent.click(await screen.findByRole("button", { name: "Create token" }));
  fireEvent.change(await screen.findByLabelText("Token name"), { target: { value: "canceled-factor" } });
  fireEvent.click(within(screen.getByRole("dialog", { name: "Create token" })).getByRole("button", { name: "Create token" }));
  const confirmation = await screen.findByRole("dialog", { name: "Confirm this sensitive action" });
  fireEvent.change(within(confirmation).getByLabelText("Authentication code"), { target: { value: "123456" } });
  fireEvent.click(within(confirmation).getByRole("button", { name: "Continue" }));
  await waitFor(() => expect(recheckStarted).toBe(true));
  expect(within(confirmation).getByRole("button", { name: "Cancel" })).toBeDisabled();
  await act(async () => window.dispatchEvent(new Event("pandbox-session-lost")));
  await screen.findByRole("heading", { name: "Sign in" });
  await act(async () => releaseRecheck(jsonResponse({})));
  expect(posts).toBe(1);
  await waitFor(() => expect(screen.queryByRole("dialog", { name: "Confirm this sensitive action" })).not.toBeInTheDocument());
  expect(screen.queryByText(/secret/)).not.toBeInTheDocument();
});

it("keeps token issuance pending after an ambiguous MFA confirmation response", async () => {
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
      throw new TypeError("MFA confirmation response timed out");
    }
  }));
  render(<App />);
  fireEvent.click(await screen.findByRole("button", { name: /Settings/ }));
  fireEvent.click(screen.getByRole("tab", { name: "Integrations" }));
  fireEvent.click(await screen.findByRole("button", { name: "Create token" }));
  fireEvent.change(await screen.findByLabelText("Token name"), { target: { value: "uncertain-confirmation" } });
  fireEvent.click(within(screen.getByRole("dialog", { name: "Create token" })).getByRole("button", { name: "Create token" }));
  const confirmation = await screen.findByRole("dialog", { name: "Confirm this sensitive action" });
  fireEvent.change(within(confirmation).getByLabelText("Authentication code"), { target: { value: "123456" } });
  fireEvent.click(within(confirmation).getByRole("button", { name: "Continue" }));
  expect(await screen.findByRole("alert")).toHaveTextContent("MFA confirmation response timed out");
  expect(confirmation).toBeVisible();
  expect(screen.queryByRole("heading", { name: "Sign in" })).not.toBeInTheDocument();
  expect(posts).toBe(1);
  expect(rechecks).toBe(1);
});

it("never retries an ambiguous service-token POST", async () => {
  let posts = 0;
  vi.stubGlobal("fetch", authenticatedFetch(async (path, init) => {
    if (path === "/api/v1/auth/me")
      return jsonResponse({ owner: { id: "owner", username: "owner", setup_state: "active" }, auth: { credential_type: "browser", mfa_enabled: false, mfa_required: false } });
    if (path === "/api/v1/service-tokens" && init?.method === "POST") {
      posts++;
      throw new TypeError("Token response was lost after submission");
    }
    if (path === "/api/v1/service-tokens") return jsonResponse({ service_tokens: [] });
  }));
  render(<App />);
  fireEvent.click(await screen.findByRole("button", { name: /Settings/ }));
  fireEvent.click(screen.getByRole("tab", { name: "Integrations" }));
  fireEvent.click(await screen.findByRole("button", { name: "Create token" }));
  fireEvent.change(await screen.findByLabelText("Token name"), { target: { value: "ambiguous-post" } });
  fireEvent.click(within(screen.getByRole("dialog", { name: "Create token" })).getByRole("button", { name: "Create token" }));
  expect(await screen.findByRole("alert")).toHaveTextContent("Token response was lost after submission");
  expect(posts).toBe(1);
  expect(screen.queryByRole("dialog", { name: "Confirm this sensitive action" })).not.toBeInTheDocument();
  expect(screen.queryByText(/secret/)).not.toBeInTheDocument();
});
