// @vitest-environment jsdom
import "@testing-library/jest-dom/vitest";
import { act, cleanup, render, screen, within } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { api, type OwnerView, type Session } from "../../api";
import { MobileMenuButton, WorkspaceSidebar } from "../../WorkspaceChrome";
import { mergeSessionProjection } from "../../sessionProjection";
import { OwnerViewProvider } from "../account/OwnerViewProvider";
import { SessionGroupsProvider } from "../sessionGroups/SessionGroupsProvider";
import { sumUnread, unreadLabel, unreadText, watched } from "./unread";

// jsdom measures no text, which the heading of a collapsed group does.
beforeEach(() => {
  Range.prototype.getBoundingClientRect = () => ({ width: 0 }) as DOMRect;
  vi.stubGlobal("ResizeObserver", class { observe() {} disconnect() {} });
});
afterEach(() => {
  cleanup();
  window.localStorage.clear();
  vi.unstubAllGlobals();
  watched.set("open", false);
  vi.restoreAllMocks();
});

const session = (id: string, unread?: number, more: Partial<Session> = {}) => ({
  id, unread, display_title: `Chat ${id}`, status: "ready", launch_mode: "headless", session_integration: "none", capabilities: [],
  repository_path: "atlas/contacts", created_at: "2026-10-23T00:00:00Z", conversation_activity: { working: false },
  display_identity: { name: id, color_key: "g01", palette_version: 1, background: "#d60000", foreground: "#ffffff" }, ...more,
}) as Session;

async function show(sandboxes: Session[], view: Partial<OwnerView> = {}, selected: string | null = null) {
  vi.spyOn(api, "ownerViewSettings").mockResolvedValue({ revision: 1, view: {
    group_by_repository: true, session_group: "repository", hidden_feed_sources: [], session_show: "all", ...view,
  } });
  vi.spyOn(api, "sessionGroups").mockResolvedValue({ revision: 1, groups: [] });
  const noop = vi.fn();
  const page = (items: Session[]) => <SessionGroupsProvider><OwnerViewProvider ownerID="owner">
    <WorkspaceSidebar owner={{ id: "owner", username: "owner", setup_state: "active", mfa_enabled: true }}
      sandboxes={items} tabs={{}} repositories={[]} selectedSandbox={selected} selectedTab={null} settingsSelected={false}
      creation={null} grouped={false} inventoryReady now={Date.now()} cursors={{}} pageLoads={{}} pageErrors={{}} width={272}
      mobileOpen={false} blocked={false} onWidth={noop} onGrouped={noop} onNew={noop} onSettings={noop} onSelectCreation={noop}
      onSelectSandbox={noop} onSelectTab={noop} onOpenTab={noop} onLoadMore={noop} onLoadMoreSessions={noop}
      canOpenTab={() => true} onHideMobile={noop} onNavigate={noop} />
    <MobileMenuButton open={false} sessions={items} selectedSandbox={selected} onOpen={noop} />
  </OwnerViewProvider></SessionGroupsProvider>;
  const rendered = render(page(sandboxes));
  await act(async () => {});
  return { update: (items: Session[]) => rendered.rerender(page(items)) };
}
const row = (id: string) => screen.getByRole("button", { name: new RegExp(`Chat ${id}: `) });
const count = (id: string) => row(id).querySelector(".unread-count")?.textContent;
const menu = () => screen.getByRole("button", { name: /^Open navigation/ }).getAttribute("aria-label");

it("counts to 99 and then shows 99+", () => {
  expect([1, 7, 99, 100].map(unreadText)).toEqual(["1", "7", "99", "99+"]);
  expect([1, 3, 99, 100].map(unreadLabel)).toEqual([
    "1 unread message", "3 unread messages", "99 unread messages", "More than 99 unread messages",
  ]);
  expect([[4, 0, 5], [60, 39], [60, 40], [100, 1], []].map(sumUnread)).toEqual([9, 99, 100, 100, 0]);
});

it("shows each count at the end of its row and in the row's name", async () => {
  await show([session("one", 1), session("many", 100), session("read"), session("linked", 14, { session_integration: "telegram" })]);
  expect(["one", "many", "read", "linked"].map(count)).toEqual(["1", "99+", undefined, "14"]);
  expect(row("one")).toHaveAccessibleName(/ · 1 unread message$/);
  expect(row("many")).toHaveAccessibleName(/ · More than 99 unread messages$/);
  expect(row("read")).not.toHaveAccessibleName(/unread/);
  expect(row("linked").lastElementChild).toHaveClass("unread-count");
  expect(row("linked").querySelector(".session-chat-mark")).toBeInTheDocument();
  expect(menu()).toBe("Open navigation, unread messages");
});

it("follows the server's updates", async () => {
  const { update } = await show([session("one", 2)]);
  update([session("one", 3)]);
  expect(count("one")).toBe("3");
  update([session("one")]);
  expect(count("one")).toBeUndefined();
  expect(menu()).toBe("Open navigation");
});

it.each([
  { counts: [3, 4], text: "7", name: "atlas/contacts · 3 sessions · 7 unread messages" },
  { counts: [60, 40], text: "99+", name: "atlas/contacts · 3 sessions · More than 99 unread messages" },
  { counts: [100, undefined], text: "99+", name: "atlas/contacts · 3 sessions · More than 99 unread messages" },
])("sums a collapsed group to $text", async ({ counts, text, name }) => {
  await show([session("one", counts[0]), session("two", counts[1]), session("gone", 5, { status: "deleting" }),
    session("robot", 9, { service_controlled: true })], { collapsed_sections: ["repository:atlas/contacts"] });
  const heading = screen.getByRole("button", { name });
  expect(heading).toHaveAttribute("aria-expanded", "false");
  expect(heading.querySelector(".unread-count")).toHaveTextContent(text);
});

it("shows no count on an open group", async () => {
  await show([session("one", 3)]);
  expect(within(screen.getByRole("heading", { level: 3 })).getByRole("button").querySelector(".unread-count")).toBeNull();
});

it("shows nothing for a hidden primary agent", async () => {
  await show([session("one", 3)], { hidden_feed_sources: ["primary"] });
  expect(count("one")).toBeUndefined();
  expect(row("one")).not.toHaveAccessibleName(/unread/);
  expect(menu()).toBe("Open navigation");
});

it("shows nothing for a sandbox being deleted or a hidden automatic one", async () => {
  await show([session("gone", 3, { deletion_phase: "removing" }), session("robot", 5, { service_controlled: true })]);
  expect(count("gone")).toBeUndefined();
  expect(screen.queryByRole("button", { name: /Chat robot/ })).not.toBeInTheDocument();
  expect(menu()).toBe("Open navigation");
});

it("shows nothing for a sandbox whose chat cannot open after an update", async () => {
  const kept = session("kept", 3, { incompatibility: { reason: "runtime", revision: 1 } as unknown as Session["incompatibility"] });
  await show([kept, session("read")]);
  expect(count("kept")).toBeUndefined();
  expect(row("kept")).not.toHaveAccessibleName(/unread/);
  expect(menu()).toBe("Open navigation");
  cleanup();
  await show([kept, session("one", 2)], { collapsed_sections: ["repository:atlas/contacts"] });
  expect(screen.getByRole("button", { name: "atlas/contacts · 2 sessions · 2 unread messages" })).toBeVisible();
});

it("leaves out the open session only while its newest message is on screen", async () => {
  await show([session("open", 2)], {}, "open");
  expect(count("open")).toBe("2");
  expect(menu()).toBe("Open navigation");
  act(() => watched.set("open", true));
  expect(count("open")).toBeUndefined();
  expect(row("open")).not.toHaveAccessibleName(/unread/);
  act(() => watched.set("open", false));
  expect(count("open")).toBe("2");
});

it("keeps the count when a lifecycle response has no conversation data", () => {
  const known = session("one", 4);
  const { unread: _unread, conversation_activity: _activity, ...response } = known;
  expect(mergeSessionProjection(known, response as Session).unread).toBe(4);
  expect(mergeSessionProjection(known, session("one")).unread).toBeUndefined();
});
