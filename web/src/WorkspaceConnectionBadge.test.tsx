// @vitest-environment jsdom
import "@testing-library/jest-dom/vitest";
import { act, cleanup, render, screen } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { MobileMenuButton } from "./WorkspaceChrome";
import { WorkspaceConnectionBadge, WorkspaceConnectionStatus, useWorkspaceConnectionBadge } from "./WorkspaceConnectionBadge";
import type { WorkspaceConnectionState } from "./workspaceStream";

afterEach(() => { cleanup(); vi.useRealTimers(); });

function ConnectionHarness({ state }: { state: WorkspaceConnectionState }) {
  const badge = useWorkspaceConnectionBadge(state);
  return <><WorkspaceConnectionStatus state={badge} /><WorkspaceConnectionBadge state={badge} /></>;
}

it("keeps a persistent text live region through warning and recovery", () => {
  vi.useFakeTimers();
  const { rerender } = render(<ConnectionHarness state="connecting" />);
  const announcement = screen.getByRole("status", { name: "Workspace connection" });
  expect(announcement).toBeEmptyDOMElement();
  act(() => vi.advanceTimersByTime(1_000));
  rerender(<ConnectionHarness state="resynchronizing" />);
  act(() => vi.advanceTimersByTime(999));
  expect(screen.queryByTitle("Reconnecting…")).not.toBeInTheDocument();
  act(() => vi.advanceTimersByTime(1));
  expect(announcement).toHaveTextContent("Reconnecting…");
  expect(screen.getByTitle("Reconnecting…")).toHaveTextContent("!");
  expect(screen.getByTitle("Reconnecting…")).toHaveAttribute("aria-hidden", "true");
  rerender(<ConnectionHarness state="live" />);
  expect(screen.getByRole("status", { name: "Workspace connection" })).toBe(announcement);
  expect(announcement).toHaveTextContent("Connected");
  act(() => vi.advanceTimersByTime(2_999));
  expect(screen.getByTitle("Connected")).toHaveClass("connected");
  act(() => vi.advanceTimersByTime(1));
  expect(screen.queryByTitle("Connected")).not.toBeInTheDocument();
  expect(announcement).toBeEmptyDOMElement();
});

it("keeps short outages silent and cancels recovery when another outage starts", () => {
  vi.useFakeTimers();
  const { rerender } = render(<ConnectionHarness state="live" />);
  const announcement = screen.getByRole("status", { name: "Workspace connection" });
  rerender(<ConnectionHarness state="backing_off" />);
  act(() => vi.advanceTimersByTime(1_999));
  rerender(<ConnectionHarness state="live" />);
  act(() => vi.advanceTimersByTime(3_000));
  expect(announcement).toBeEmptyDOMElement();
  rerender(<ConnectionHarness state="offline" />);
  act(() => vi.advanceTimersByTime(2_000));
  rerender(<ConnectionHarness state="live" />);
  act(() => vi.advanceTimersByTime(1_500));
  rerender(<ConnectionHarness state="connecting" />);
  expect(announcement).toBeEmptyDOMElement();
  act(() => vi.advanceTimersByTime(1_999));
  expect(screen.queryByTitle("Reconnecting…")).not.toBeInTheDocument();
  act(() => vi.advanceTimersByTime(1));
  expect(announcement).toHaveTextContent("Reconnecting…");
});

it("clears badges and timers for authentication and unmount", () => {
  vi.useFakeTimers();
  const { rerender, unmount } = render(<ConnectionHarness state="connecting" />);
  const announcement = screen.getByRole("status", { name: "Workspace connection" });
  act(() => vi.advanceTimersByTime(2_000));
  rerender(<ConnectionHarness state="auth_required" />);
  expect(announcement).toBeEmptyDOMElement();
  expect(vi.getTimerCount()).toBe(0);
  rerender(<ConnectionHarness state="live" />);
  expect(announcement).toBeEmptyDOMElement();
  rerender(<ConnectionHarness state="offline" />);
  rerender(<ConnectionHarness state="auth_required" />);
  act(() => vi.advanceTimersByTime(2_000));
  expect(announcement).toBeEmptyDOMElement();
  rerender(<ConnectionHarness state="connecting" />);
  unmount();
  expect(vi.getTimerCount()).toBe(0);
});

it("keeps the live region outside the mobile button and inert workspace", () => {
  render(<>
    <WorkspaceConnectionStatus state="reconnecting" />
    <main inert><MobileMenuButton open={false} connectionBadge="reconnecting" onOpen={vi.fn()} /></main>
  </>);
  const announcement = screen.getByRole("status", { name: "Workspace connection" });
  expect(announcement).toHaveTextContent("Reconnecting…");
  expect(announcement.closest("main, aside, button")).toBeNull();
  const button = screen.getByLabelText("Open navigation");
  expect(button).toContainElement(screen.getByTitle("Reconnecting…"));
  expect(button.querySelector('[role="status"]')).toBeNull();
});
