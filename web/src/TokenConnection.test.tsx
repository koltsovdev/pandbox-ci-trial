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

  const unavailable = () => new APIError({ status: 503, code: "dependency_unavailable", body: {}, message: "Could not confirm" });
  const submit = (value: string) => {
    fireEvent.click(screen.getByRole("button", { name: "Connect GitHub" }));
    fireEvent.change(screen.getByLabelText("Personal access token"), { target: { value } });
    fireEvent.click(within(screen.getByRole("dialog", { name: "GitHub" })).getByRole("button", { name: "Connect GitHub" }));
  };

  it.each([["a 503", unavailable()], ["a lost connection", new TypeError("Failed to fetch")]])("reads the state again when %s leaves a save unconfirmed", async (_, failure) => {
    const onChanged = vi.fn().mockResolvedValue(undefined);
    render(<TokenConnection source="github" connected={false} connect={vi.fn().mockRejectedValue(failure)} onChanged={onChanged} />);
    submit("ghp_x");
    expect(await screen.findByRole("alert")).toHaveTextContent("Could not confirm that the GitHub token was saved. Check the status and try again.");
    expect(onChanged).toHaveBeenCalledOnce();
  });

  it("drops the doubt and the token once the state shows that it was saved", async () => {
    const connect = vi.fn().mockRejectedValue(unavailable());
    const onChanged = vi.fn(async () => { view.rerender(card(true)); });
    const card = (connected: boolean) => <TokenConnection source="github" connected={connected} connect={connect} onChanged={onChanged} />;
    const view = render(card(false));
    submit("ghp_x");
    expect(await screen.findByText("Credentials saved")).toBeVisible();
    await waitFor(() => expect(screen.getByRole("button", { name: "Disconnect" })).toBeEnabled());
    expect(screen.queryByRole("alert")).toBeNull();
    view.rerender(card(false));
    expect(screen.getByLabelText("Personal access token")).toHaveValue("");
    // Disconnected in another tab: the old doubt is not news again.
    expect(screen.queryByRole("alert")).toBeNull();
  });

  it("drops the doubt about a disconnect for good once the state shows it", async () => {
    vi.spyOn(api, "disconnectIntegration").mockRejectedValue(unavailable());
    const card = (connected: boolean) => <TokenConnection source="github" connected={connected} connect={vi.fn()} onChanged={vi.fn().mockResolvedValue(undefined)} />;
    const view = render(card(true));
    fireEvent.click(screen.getByRole("button", { name: "Manage GitHub" }));
    fireEvent.click(screen.getByRole("button", { name: "Disconnect" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("Could not confirm that GitHub was disconnected.");
    view.rerender(card(false));
    expect(screen.queryByRole("alert")).toBeNull();
    view.rerender(card(true));
    expect(screen.queryByRole("alert")).toBeNull();
  });

  it("keeps a refusal when another tab connects meanwhile, until the next action", async () => {
    const connect = vi.fn().mockRejectedValue(new APIError({ status: 400, code: "invalid_github_token", body: {}, message: "GitHub could not verify this token" }));
    const card = (connected: boolean) => <TokenConnection source="github" connected={connected} connect={connect} onChanged={vi.fn().mockResolvedValue(undefined)} />;
    const view = render(card(false));
    submit("ghp_b");
    expect(await screen.findByRole("alert")).toHaveTextContent("GitHub could not verify this token");
    view.rerender(card(true));
    expect(screen.getByRole("alert")).toHaveTextContent("GitHub could not verify this token");
    expect(screen.queryByText("Disconnect unconfirmed")).toBeNull();
    vi.spyOn(api, "disconnectIntegration").mockResolvedValue(undefined);
    fireEvent.click(screen.getByRole("button", { name: "Disconnect" }));
    await waitFor(() => expect(screen.queryByRole("alert")).toBeNull());
  });

  it.each([[503, "Could not confirm that GitHub was disconnected. Check the status and try again."], [400, "GitHub was not disconnected: Refused"]])("tells an unconfirmed disconnect from a refused one: %i", async (status, text) => {
    vi.spyOn(api, "disconnectIntegration").mockRejectedValue(new APIError({ status, body: {}, message: "Refused" }));
    const onChanged = vi.fn().mockResolvedValue(undefined);
    render(<TokenConnection source="github" connected connect={vi.fn()} onChanged={onChanged} />);
    fireEvent.click(screen.getByRole("button", { name: "Manage GitHub" }));
    fireEvent.click(screen.getByRole("button", { name: "Disconnect" }));
    expect(await screen.findByRole("alert")).toHaveTextContent(text);
    expect(onChanged).toHaveBeenCalledOnce();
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
