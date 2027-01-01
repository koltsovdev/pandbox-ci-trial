// @vitest-environment jsdom
import "@testing-library/jest-dom/vitest";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { TerminalHeader, WorkspaceSidebar, useTerminalRename } from "./WorkspaceChrome";
import { api, type Session, type TerminalResource } from "./api";
import { OwnerViewProvider } from "./features/account/OwnerViewProvider";
import { SessionGroupsProvider } from "./features/sessionGroups/SessionGroupsProvider";

const sandbox = {
  id: "sandbox-1", display_title: "io",
  repository_id: "7",
  status: "ready",
  capabilities: [],
  tools: [],
  created_at: "2026-09-23T00:00:00Z",
  display_identity: { name: "io", color_key: "g01", palette_version: 1, background: "#d60000", foreground: "#ffffff" },
} as Session;

const tab = {
  id: "tab-1", session_id: sandbox.id, operation_id: "open-1", generation: 1,
  title: "Codex @ pandbox", argv: ["codex"], working_dir: "/workspace/pandbox",
  environment: [], launch_kind: "codex", state: "running", runtime_incarnation: "runtime-1",
  controller_epoch: 1, earliest_cursor: 1, latest_cursor: 2, output_truncated: false,
  display_state: "live", created_at: "2026-09-23T00:00:00Z", updated_at: "2026-09-23T00:00:00Z",
  agent: { kind: "codex", activity: "idle", model: "gpt-5", effort: "high", revision: 1, pending_input_count: 0, observed_at: new Date().toISOString() },
} as TerminalResource;

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

function RenameHarness() {
  const rename = useTerminalRename(() => undefined);
  return <TerminalHeader tab={tab} sandbox={sandbox} repository="example/pandbox" now={Date.now()} rename={rename} closing={false} onClose={() => undefined} />;
}

it("uses one inline rename flow with Unicode validation and retryable errors", async () => {
  let attempts = 0;
  vi.stubGlobal("fetch", vi.fn(async (_path: string, init?: RequestInit) => {
    attempts++;
    const title = JSON.parse(String(init?.body)).title;
    if (attempts === 1) return { ok: false, status: 503, json: async () => ({ error: { message: "Rename unavailable" } }), headers: { get: (): string | null => null } };
    return { ok: true, status: 200, json: async () => ({ terminal: { ...tab, title } }), headers: { get: (): string | null => null } };
  }));
  render(<RenameHarness />);
  fireEvent.click(screen.getByRole("button", { name: tab.title }));
  fireEvent.click(screen.getByRole("menuitem", { name: "Rename session" }));
  const input = screen.getByLabelText("Session name");
  expect([input.getAttribute("spellcheck"), input.getAttribute("autocorrect"), input.getAttribute("autocapitalize")]).toEqual(["false", "off", "none"]);
  fireEvent.change(input, { target: { value: "界".repeat(81) } });
  fireEvent.keyDown(input, { key: "Enter" });
  expect(await screen.findByRole("alert")).toHaveTextContent("80 characters");
  expect(attempts).toBe(0);
  fireEvent.change(input, { target: { value: "ア".repeat(4) + " 🚀" } });
  fireEvent.click(screen.getByRole("button", { name: "Save Session name" }));
  expect(await screen.findByRole("alert")).toHaveTextContent("Rename unavailable");
  fireEvent.click(screen.getByRole("button", { name: "Save Session name" }));
  await waitFor(() => expect(screen.queryByLabelText("Session name")).not.toBeInTheDocument());
  expect(attempts).toBe(2);
});

function sidebarProperties() {
  return {
    owner: { id: "owner", username: "owner", setup_state: "active" as const, mfa_enabled: false },
    sandboxes: [sandbox], tabs: { [sandbox.id]: [tab] }, repositories: [{ id: "7", source: "gitlab" as const, name: "pandbox", path_with_namespace: "example/pandbox", default_branch: "main" }],
    selectedSandbox: sandbox.id, selectedTab: tab.id, settingsSelected: false, creation: null,
    grouped: false, inventoryReady: true, now: Date.now(), cursors: {}, pageLoads: {}, pageErrors: {}, width: 272,
    mobileOpen: false, blocked: false, onWidth: vi.fn(), onGrouped: vi.fn(), onNew: vi.fn(), onSettings: vi.fn(), onSelectCreation: vi.fn(), onSelectSandbox: vi.fn(), onSelectTab: vi.fn(), onOpenTab: vi.fn(), onLoadMore: vi.fn(), onLoadMoreSessions: vi.fn(), canOpenTab: () => true, onHideMobile: vi.fn(), onNavigate: vi.fn(),
  };
}

function renderWithGroups(sidebar: React.ReactNode) {
  vi.spyOn(api, "ownerViewSettings").mockResolvedValue({ revision: 1, view: {
    group_by_repository: false, session_group: "groups", hidden_feed_sources: [], session_show: "all",
  } });
  vi.spyOn(api, "sessionGroups").mockResolvedValue({ revision: 1, groups: [
    { id: "one", name: "Release", session_ids: [] },
  ] });
  render(<SessionGroupsProvider>
    <OwnerViewProvider ownerID="owner">{sidebar}</OwnerViewProvider>
  </SessionGroupsProvider>);
}

it("returns focus to the second terminal tab after escaping New group from its menu", async () => {
  HTMLInputElement.prototype.scrollIntoView ??= vi.fn();
  const second = { ...tab, id: "tab-2", operation_id: "open-2", title: "Second tab" };
  renderWithGroups(<WorkspaceSidebar {...sidebarProperties()} tabs={{ [sandbox.id]: [tab, second] }} />);
  screen.getByRole("navigation", { name: "Sessions" }).scrollTo = vi.fn();
  const menus = await screen.findAllByRole("button", { name: "Move sandbox" });
  const row = screen.getByRole("button", { name: "Second tab: Idle" });
  fireEvent.click(menus[1]);
  fireEvent.click(screen.getByRole("menuitem", { name: "New group…" }));
  const input = screen.getByRole("textbox", { name: "Group name" });
  expect(input).toHaveFocus();
  fireEvent.keyDown(input, { key: "Escape" });
  expect(row).toHaveFocus();
});

it("uses Move sandbox on both the terminal sandbox trigger and its menu", async () => {
  renderWithGroups(<WorkspaceSidebar {...sidebarProperties()} grouped tabs={{}} selectedTab={null} />);
  fireEvent.click(await screen.findByRole("button", { name: "Move sandbox" }));
  expect(screen.getByRole("menu", { name: "Move sandbox" })).toHaveTextContent("Move sandbox");
});

it("renders flat and grouped views from the same rows and keeps the pinned controls accessible", () => {
  const properties = sidebarProperties();
  const view = render(<WorkspaceSidebar {...properties as any} />);
  expect(screen.getByRole("button", { name: "Codex @ pandbox: Idle" })).toBeVisible();
  expect(screen.queryByRole("button", { name: /^io$/i })).not.toBeInTheDocument();
  expect(screen.queryByRole("button", { name: /Questions/ })).not.toBeInTheDocument();
  const onQuestions = vi.fn(() => true);
  view.rerender(<WorkspaceSidebar {...properties as any} questions={{ count: 3, selected: true, onSelect: onQuestions }} />);
  expect(screen.getByRole("button", { name: "Questions, 3 open" })).toHaveAttribute("aria-current", "page");
  fireEvent.click(screen.getByRole("button", { name: "Questions, 3 open" }));
  expect(onQuestions).toHaveBeenCalled();
  expect(screen.getByRole("button", { name: /Settings/ })).toContainElement(screen.getByLabelText("Two-factor authentication is not enabled"));
  view.rerender(<WorkspaceSidebar {...properties as any} grouped />);
  expect(screen.getByRole("region", { name: "example/pandbox" })).toContainElement(screen.getByRole("button", { name: /^io$/i }));
  fireEvent.keyDown(screen.getByRole("separator", { name: "Resize sidebar" }), { key: "ArrowRight" });
  expect(properties.onWidth).toHaveBeenCalledWith(288);
  view.rerender(<WorkspaceSidebar {...properties as any} grouped mobileOpen />);
  expect(screen.getByRole("button", { name: "Hide menu" })).toHaveFocus();
  fireEvent.click(screen.getByRole("button", { name: "Codex @ pandbox: Idle" }));
  expect(properties.onSelectTab).toHaveBeenCalledWith(sandbox.id, tab.id);
  expect(properties.onNavigate).toHaveBeenLastCalledWith("workspace");
  fireEvent.click(screen.getByRole("button", { name: "Open tab in io" }));
  expect(properties.onOpenTab).toHaveBeenCalledWith(sandbox);
  expect(properties.onNavigate).toHaveBeenLastCalledWith("modal");
  fireEvent.click(screen.getByRole("button", { name: "New session" }));
  expect(properties.onNew).toHaveBeenCalledTimes(1);
  expect(properties.onNavigate).toHaveBeenLastCalledWith("modal");
  fireEvent.click(screen.getByRole("button", { name: "Hide menu" }));
  expect(properties.onHideMobile).toHaveBeenCalledTimes(1);
  const sibling = { ...tab, id: "tab-2", operation_id: "open-2" };
  view.rerender(<WorkspaceSidebar {...properties as any} grouped selectedTab={sibling.id} tabs={{ [sandbox.id]: [tab, sibling] }} />);
  const sameNames = screen.getAllByRole("button", { name: "Codex @ pandbox: Idle" });
  expect(sameNames.map(button => button.getAttribute("data-terminal-id"))).toEqual([tab.id, sibling.id]);
  expect(sameNames[0]).not.toHaveAttribute("aria-current");
  expect(sameNames[1]).toHaveAttribute("aria-current", "page");
  fireEvent.click(sameNames[1]);
  expect(properties.onSelectTab).toHaveBeenLastCalledWith(sandbox.id, sibling.id);
  view.rerender(<WorkspaceSidebar {...properties as any} inventoryReady={false} connectionBadge="reconnecting" />);
  expect(screen.queryByText("Workspace reconnecting")).not.toBeInTheDocument();
  expect(screen.getByTitle("Reconnecting…").parentElement).toHaveClass("brand-mark");
});

it("dims the last known status in a disconnected tab header", () => {
  const rename = { state: null, busy: false, begin: vi.fn(), change: vi.fn(), cancel: vi.fn(), save: vi.fn(async () => undefined) };
  render(<TerminalHeader tab={{ ...tab, transport_stale: true }} sandbox={sandbox} repository="repo" now={Date.now()} rename={rename} closing={false} onClose={vi.fn()} />);
  expect(screen.getByText("Idle").closest(".runtime-status")).toHaveClass("stale");
  expect(screen.getByRole("img", { name: "Idle" })).toHaveClass("unknown");
  expect(screen.queryByText("Reconnecting…")).not.toBeInTheDocument();
});

it('keeps one headless row in either grouping without Terminal controls',()=>{
 const headless:Session={...sandbox,launch_mode:'headless',display_title:'Codex @ private',session_integration:'api',repository_path:'group/private',ready_for_work:true,runtime_reachable:true,active_executions:1,agent_selection:{kind:'codex',model:'gpt-6-sol',effort:'high'}};
 const now=Date.now();
 const props={owner:{id:'owner',username:'owner',setup_state:'active' as const},sandboxes:[headless],tabs:{[headless.id]:[tab]},repositories:[],selectedSandbox:null,selectedTab:null,settingsSelected:false,creation:null,inventoryReady:true,now,cursors:{},pageLoads:{},pageErrors:{},width:288,mobileOpen:false,blocked:false,onWidth:vi.fn(),onGrouped:vi.fn(),onNew:vi.fn(),onSettings:vi.fn(),onSelectCreation:vi.fn(),onSelectSandbox:vi.fn(),onSelectTab:vi.fn(),onOpenTab:vi.fn(),onLoadMore:vi.fn(),onLoadMoreSessions:vi.fn(),canOpenTab:()=>false,onHideMobile:vi.fn(),onNavigate:vi.fn(),runtimeSource:{connected:true,health:'healthy',observedAt:new Date(now).toISOString()}};
 const {rerender}=render(<WorkspaceSidebar {...props} grouped={false}/>);
 expect(screen.getByRole('button',{name:'API sandbox io · Codex @ private: Working'})).toBeInTheDocument();
 expect(screen.getByRole('img',{name:'Working'}).querySelectorAll('i')).toHaveLength(9);
 expect(screen.getByText('API')).toBeInTheDocument();
 expect(screen.queryByLabelText('Rename tab')).not.toBeInTheDocument();
 expect(screen.queryByRole('button',{name:/Open tab/})).not.toBeInTheDocument();
 rerender(<WorkspaceSidebar {...props} grouped />);
 expect(screen.getAllByRole('button',{name:'API sandbox io · Codex @ private: Working'})).toHaveLength(1);
 expect(screen.queryByRole('button',{name:'Group by sandbox'})).not.toBeInTheDocument();
 expect(document.querySelectorAll('.tab-list')).toHaveLength(0);
 const interactive={...sandbox,id:'interactive'};
 rerender(<WorkspaceSidebar {...props} sandboxes={[headless,interactive]} tabs={{[interactive.id]:[{...tab,session_id:interactive.id}]}} grouped={false} />);
 expect(document.querySelectorAll('.session-row')).toHaveLength(2);
 expect(screen.getAllByText('API')).toHaveLength(1);
 expect(screen.queryByRole('button',{name:/^Rename (session|tab)$/i})).not.toBeInTheDocument();
 expect(screen.getByRole('button',{name:'Group by sandbox'})).toBeEnabled();
});

it("shows the selected terminal's recap without changing its title or model", () => {
  function Harness() {
    const rename = useTerminalRename(() => undefined);
    return <TerminalHeader tab={{ ...tab, recap: { summary: 'Login fixed. Checking tests.', updated_at: new Date().toISOString() } }} sandbox={sandbox} repository="example/pandbox" now={Date.now()} rename={rename} closing={false} onClose={() => undefined} />;
  }
  render(<Harness />);
  expect(screen.getByText('Login fixed. Checking tests.').closest('header')).toBeInTheDocument();
  expect(screen.getByRole('heading', { name: tab.title })).toBeInTheDocument();
  expect(screen.getByText('Model: gpt-5')).toBeInTheDocument();
});

it("prefers the immutable session description in interactive terminal headers", () => {
  function Harness() {
    const rename = useTerminalRename(() => undefined);
    return <TerminalHeader tab={{ ...tab, recap: { summary: "Old generated recap", updated_at: new Date().toISOString() } }} sandbox={{ ...sandbox, task_description: "Rebuild the search index · example/project · batch 42" }} repository="example/project" now={Date.now()} rename={rename} closing={false} onClose={() => undefined} />;
  }
  render(<Harness />);
  expect(screen.getByText("Rebuild the search index · example/project · batch 42").closest("header")).toBeInTheDocument();
  expect(screen.queryByText("Old generated recap")).not.toBeInTheDocument();
});

it.each([false,true])("allows Force close while closing, cleanup unconfirmed=%s",(unconfirmed)=>{
 const force=vi.fn();
 const rename={busy:false,state:null,begin:vi.fn(),change:vi.fn(),cancel:vi.fn(),save:vi.fn(async()=>undefined)};
 const stopping:TerminalResource={...tab,state:'stopping',...(unconfirmed?{cleanup_status:'unconfirmed' as const,end_reason:'termination_unconfirmed'}:{})};
 render(<TerminalHeader tab={stopping} sandbox={sandbox} repository="repo" now={Date.now()} rename={rename} closing onClose={vi.fn()} onForceClose={force}/>);
 expect(screen.getByRole('button',{name:unconfirmed?'Cleanup unconfirmed':'Closing…'})).toBeDisabled();
 const button=screen.getByRole('button',{name:'Force close'});expect(button).toBeEnabled();fireEvent.click(button);expect(force).toHaveBeenCalledOnce();
 if(unconfirmed)expect(screen.getByRole('alert')).toHaveTextContent('Process cleanup is not confirmed');
});
