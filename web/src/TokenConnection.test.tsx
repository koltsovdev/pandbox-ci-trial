// @vitest-environment jsdom
import '@testing-library/jest-dom/vitest'
import { MantineProvider } from "@mantine/core";
import type { ReactElement } from "react";
import { cleanup, fireEvent, render as renderComponent, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { api, APIError } from "./api";
import { TokenConnection } from "./TokenConnection";

beforeEach(() => { vi.stubGlobal("matchMedia", vi.fn().mockReturnValue({ matches: false, addEventListener: vi.fn(), removeEventListener: vi.fn() })); });

const render = (view: ReactElement) => renderComponent(view, { wrapper: MantineProvider });

describe("token connections", () => {
  afterEach(() => { cleanup();vi.unstubAllGlobals(); vi.restoreAllMocks(); });

  it("connects GitHub with the same control as GitLab and shows the permissions hint", async () => {
    const connect = vi.fn().mockResolvedValue({ connected: true, token_type: "fine_grained" });
    const onChanged = vi.fn().mockResolvedValue(undefined);
    render(<TokenConnection source="github" connected={false} connect={connect} onChanged={onChanged} hint="Contents: read and write, Metadata: read" />);
    expect(screen.getByRole("heading", { name: "GitHub" })).toBeInTheDocument();
    expect(screen.getByText("Not connected")).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: "Connect GitHub" }));
    expect(screen.getByText(/Contents: read and write/)).toBeInTheDocument();
    fireEvent.change(screen.getByLabelText("Personal access token"), { target: { value: "github_pat_x" } });
    fireEvent.click(within(screen.getByRole("dialog", { name: "GitHub" })).getByRole("button", { name: "Connect GitHub" }));
    await waitFor(() => expect(onChanged).toHaveBeenCalledOnce());
    expect(connect).toHaveBeenCalledWith("github_pat_x");
  });

  it("shows why a token was refused and keeps the form", async () => {
    const connect = vi.fn().mockRejectedValue(new APIError({ status: 400, code: "invalid_github_token", body: {}, message: "This classic GitHub token needs the repo scope" }));
    const onChanged = vi.fn();
    render(<TokenConnection source="github" connected={false} connect={connect} onChanged={onChanged} />);
    fireEvent.click(screen.getByRole("button", { name: "Connect GitHub" }));
    fireEvent.change(screen.getByLabelText("Personal access token"), { target: { value: "ghp_x" } });
    fireEvent.click(within(screen.getByRole("dialog", { name: "GitHub" })).getByRole("button", { name: "Connect GitHub" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("This classic GitHub token needs the repo scope");
    expect(onChanged).not.toHaveBeenCalled();
  });

  it("disconnects GitHub like GitLab", async () => {
    const disconnect = vi.spyOn(api, "disconnectIntegration").mockResolvedValue(undefined);
    const onChanged = vi.fn().mockResolvedValue(undefined);
    render(<TokenConnection source="github" connected connect={vi.fn()} onChanged={onChanged} />);
    expect(screen.getByText("Connected")).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: "Manage GitHub" }));
    fireEvent.click(screen.getByRole("button", { name: "Disconnect" }));
    await waitFor(() => expect(onChanged).toHaveBeenCalledOnce());
    expect(disconnect).toHaveBeenCalledWith("github");
  });

  it("explains a failed disconnect instead of failing silently", async () => {
    vi.spyOn(api, "disconnectIntegration").mockRejectedValue(new TypeError("Failed to fetch"));
    const onChanged = vi.fn().mockResolvedValue(undefined);
    render(<TokenConnection source="gitlab" connected connect={vi.fn()} onChanged={onChanged} />);
    fireEvent.click(screen.getByRole("button", { name: "Manage GitLab" }));
    fireEvent.click(screen.getByRole("button", { name: "Disconnect" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("Could not confirm that GitLab was disconnected. Check the status and try again.");
    expect(onChanged).toHaveBeenCalledOnce();
    expect(screen.getByText("Credentials saved")).toBeVisible();
  });
});
