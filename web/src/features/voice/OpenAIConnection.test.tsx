// @vitest-environment jsdom
import "@testing-library/jest-dom/vitest";
import { MantineProvider } from "@mantine/core";
import type { ReactElement } from "react";
import { cleanup, fireEvent, render as renderComponent, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { advanceAuthContext, type IntegrationStatus } from "../../api";
import { OpenAIConnection } from "./OpenAIConnection";

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  localStorage.clear();
});

const status = (openai: boolean): IntegrationStatus => ({ gitlab: false, openai, codex_connection: { state: "not_connected", can_launch: false } });
function reply(status: number, body: unknown) {
  return vi.fn(async () => new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } }));
}
const render = (view: ReactElement) => renderComponent(view, { wrapper: MantineProvider });

async function connect(fetch: ReturnType<typeof reply>, saved: boolean, reads = saved ? 1 : 0) {
  advanceAuthContext();
  vi.stubGlobal("fetch", fetch);
  const onChanged = vi.fn(async () => {});
  render(<OpenAIConnection status={status(false)} onChanged={onChanged} />);
  expect(screen.getByRole("heading", { name: "OpenAI API" })).toBeInTheDocument();
  fireEvent.click(screen.getByRole("button", { name: "Connect OpenAI API" }));
  fireEvent.change(screen.getByLabelText("API key"), { target: { value: " sk-secret-key " } });
  fireEvent.click(within(screen.getByRole("dialog", { name: "OpenAI API" })).getByRole("button", { name: "Connect OpenAI" }));
  const message = await screen.findByRole(saved ? "status" : "alert");
  // The key leaves the field once it is saved and never reaches browser storage.
  if (saved) expect(screen.getByLabelText("API key")).toHaveValue("");
  expect(JSON.stringify(localStorage)).not.toContain("sk-secret-key");
  expect(onChanged).toHaveBeenCalledTimes(reads);
  expect(fetch).toHaveBeenCalledWith("/api/v1/integrations/openai", expect.objectContaining({ method: "PUT", body: JSON.stringify({ key: "sk-secret-key" }) }));
  return message.textContent ?? "";
}

beforeEach(() => { vi.stubGlobal("matchMedia", vi.fn().mockReturnValue({ matches: false, addEventListener: vi.fn(), removeEventListener: vi.fn() })); });


describe("OpenAI connection", () => {
  it("connects, clears the key field and states the check limitation", async () => {
    expect(await connect(reply(200, { connected: true, check: "verified" }), true)).toMatch(/Connected\. The check does not prove billing or transcription access/);
  });
  it("saves a restricted key with a note", async () => {
    expect(await connect(reply(200, { connected: true, check: "restricted" }), true)).toMatch(/may not list models/);
  });
  it("reports a rejected key", async () => {
    expect(await connect(reply(400, { error: { code: "openai_key_rejected", message: "OpenAI rejected this API key" } }), false)).toBe("OpenAI rejected this key.");
  });
  it("does not call the key invalid when the check could not run", async () => {
    expect(await connect(reply(503, { error: { code: "openai_check_unavailable", message: "x" } }), false)).toBe("Could not check the key with OpenAI. The key was not saved; try again.");
  });
  it("does not claim that an unconfirmed key was not saved", async () => {
    expect(await connect(reply(503, { error: { code: "dependency_unavailable", message: "x" } }), false, 1)).toBe("Could not confirm that the OpenAI key was saved. Check the status and try again.");
  });
  it("disconnects", async () => {
    advanceAuthContext();
    const fetch = vi.fn(async () => new Response(null, { status: 204 }));
    vi.stubGlobal("fetch", fetch);
    const onChanged = vi.fn(async () => {});
    render(<OpenAIConnection status={status(true)} onChanged={onChanged} />);
    fireEvent.click(screen.getByRole("button", { name: "Manage OpenAI API" }));
    fireEvent.click(screen.getByRole("button", { name: "Disconnect" }));
    await waitFor(() => expect(onChanged).toHaveBeenCalled());
    expect(fetch).toHaveBeenCalledWith("/api/v1/integrations/openai", expect.objectContaining({ method: "DELETE" }));
  });

  it("says a failed disconnect was not confirmed instead of reporting a save failure", async () => {
    advanceAuthContext();
    const fetch = vi.fn(async () => { throw new TypeError("Failed to fetch"); });
    vi.stubGlobal("fetch", fetch);
    const onChanged = vi.fn(async () => {});
    render(<OpenAIConnection status={status(true)} onChanged={onChanged} />);
    fireEvent.click(screen.getByRole("button", { name: "Manage OpenAI API" }));
    fireEvent.click(screen.getByRole("button", { name: "Disconnect" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("Could not confirm that OpenAI was disconnected. Check the status and try again.");
    expect(onChanged).toHaveBeenCalledOnce();
    expect(screen.getByText("Credentials saved")).toBeVisible();
  });
});
