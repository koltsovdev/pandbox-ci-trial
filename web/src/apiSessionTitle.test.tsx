// @vitest-environment jsdom
import "@testing-library/jest-dom/vitest";
import { MantineProvider } from "@mantine/core";
import { cleanup, render as renderComponent, screen } from "@testing-library/react";
import type { ComponentProps, ReactElement, ReactNode } from "react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import type { Session, TerminalResource } from "./api";
import { HeadlessSandboxView } from "./HeadlessSandboxView";
import { identifySandboxReadings } from "./features/statistics/SandboxUsageTable";
import { WorkspaceSidebar } from "./WorkspaceChrome";

const wrapper = ({ children }: { children: ReactNode }) => <MantineProvider env="test">{children}</MantineProvider>;
const render = (view: ReactElement) => renderComponent(view, { wrapper });

beforeEach(() => {
  vi.stubGlobal("matchMedia", vi.fn().mockReturnValue({ matches: false, addEventListener: vi.fn(), removeEventListener: vi.fn() }));
});
afterEach(() => { cleanup(); vi.unstubAllGlobals(); });

const apiSandbox: Session = {
  id: "task", display_title: "Rebuild the index · group/nested/repository · batch 102", status: "ready", launch_mode: "headless", session_integration: "api", capabilities: [],
  created_at: "2026-10-28", task_description: "Rebuild the index · group/nested/repository · batch 102",
};

const repository = {
  repository_path: "group/project",
  agent_selection: { kind: "codex", model: "gpt-6-sol", effort: "high" },
} satisfies Partial<Session>;

it.each([
  "Rebuild the index · group/nested/repository · batch 102",
  "Import records · pending",
  "Rebuild the search index",
  "Claude connection check",
  "ا".repeat(12) + " RTL title",
  "Audit links\nProduce a report",
  "Audit links @ project",
])("uses the full task label %j for any repository", (task_description) => {
  const session = { ...apiSandbox, ...repository, task_description, display_title: task_description };
  expect(identifySandboxReadings([{ id: session.id }], [session], {})[0].title).toBe(task_description);
});

it.each([undefined, "", " \n "])("keeps the existing fallback for an empty task label %j", (task_description) => {
  const session = { ...apiSandbox, ...repository, task_description, display_title: "Codex @ project" };
  const unnamed = { ...apiSandbox, id: "other", task_description, display_title: "API session" };
  const rows = identifySandboxReadings([{ id: session.id }, { id: unnamed.id }], [session, unnamed], {});
  expect(rows.map(row => row.title)).toEqual(["Codex @ project", "API session"]);
});

function sidebarProps(sandbox: Session): ComponentProps<typeof WorkspaceSidebar> {
  return {
    owner: { id: "owner", username: "owner", setup_state: "active" }, sandboxes: [sandbox], tabs: {}, repositories: [],
    selectedSandbox: sandbox.id, selectedTab: null, settingsSelected: false, creation: null,
    grouped: false, inventoryReady: true, now: 0, cursors: {}, pageLoads: {}, pageErrors: {}, width: 288,
    mobileOpen: false, blocked: false, onWidth: vi.fn(), onGrouped: vi.fn(), onNew: vi.fn(), onSettings: vi.fn(),
    onSelectCreation: vi.fn(), onSelectSandbox: vi.fn(), onSelectTab: vi.fn(), onOpenTab: vi.fn(), onLoadMore: vi.fn(),
    onLoadMoreSessions: vi.fn(), canOpenTab: () => false, onHideMobile: vi.fn(), onNavigate: vi.fn(),
  };
}

it("keeps the complete task title and groups by the linked repository", () => {
  const properties = sidebarProps({ ...apiSandbox, repository_path: "conflicting/metadata" });
  const { rerender, unmount } = render(<WorkspaceSidebar {...properties} />);
  const name = /^API sandbox · Rebuild the index · group\/nested\/repository · batch 102:/;
  const row = screen.getByRole("button", { name });
  expect(screen.getByRole("region", { name: "conflicting/metadata" })).toContainElement(row);
  expect(row).toHaveAttribute("title", apiSandbox.task_description);
  rerender(<WorkspaceSidebar {...properties} grouped />);
  expect(screen.getAllByRole("button", { name })).toHaveLength(1);
  unmount();

  render(<HeadlessSandboxView sandbox={apiSandbox} onDelete={vi.fn()} />);
  const heading = screen.getByRole("heading", { name: apiSandbox.task_description });
  expect(heading).toBeVisible();
  expect(heading).toHaveAttribute("title", apiSandbox.task_description);
  expect(screen.getAllByText(apiSandbox.task_description!)).toHaveLength(1);
  expect(heading).toContainElement(screen.getByText(apiSandbox.task_description!));
});

it("keeps the complete repository suffix in the visual fallback title", () => {
  const described = { ...apiSandbox, ...repository, task_description: "Audit links @ project", display_title: "Audit links @ project" };
  const fallback = { ...described, id: "fallback", task_description: "", display_title: "Codex @ project" };
  render(<WorkspaceSidebar {...sidebarProps(described)} sandboxes={[described, fallback]} />);
  const project = screen.getByRole("region", { name: "group/project" });
  const task = screen.getByRole("button", { name: /^API sandbox · Audit links @ project:/ });
  const agent = screen.getByRole("button", { name: /^API sandbox · Codex @ project:/ });
  expect(project).toContainElement(task);
  expect(project).toContainElement(agent);
  expect(task.querySelector(".session-row-title strong")).toHaveTextContent(/^Audit links @ project$/);
  expect(agent.querySelector(".session-row-title strong")).toHaveTextContent(/^Codex @ project$/);
});

it.each(["ا".repeat(12) + " RTL title", "Audit links\nProduce a report"])(
  "keeps %j available in both views",
  (task_description) => {
    const sandbox = { ...apiSandbox, task_description, display_title: task_description };
    const accessibleTitle = task_description.replace("\n", " ");
    const { unmount } = render(<WorkspaceSidebar {...sidebarProps(sandbox)} />);
    const row = screen.getByRole("button", { name: name => name.replace(/\s+/gu, " ") === `API sandbox · ${accessibleTitle}: Status unavailable` });
    const title = row.querySelector(".session-row-title strong");
    expect(title).toHaveAttribute("dir", "auto");
    expect(title?.textContent).toBe(task_description);
    expect(row).toHaveAttribute("title", task_description);
    unmount();

    render(<HeadlessSandboxView sandbox={sandbox} onDelete={vi.fn()} />);
    const heading = screen.getByRole("heading", { name: name => name.replace(/\s+/gu, " ") === accessibleTitle });
    expect(heading).toHaveAttribute("dir", "auto");
    expect(heading).toHaveAttribute("title", task_description);
    expect(heading.textContent).toBe(task_description);
  },
);

it("keeps the tab title or repository name for interactive sessions in Resources", () => {
  const session = { ...apiSandbox, ...repository, launch_mode: "interactive" as const, display_title: "Atlas" };
  const tab = { id: "tab", session_id: session.id, title: "Build logs" } as TerminalResource;
  const readings = [{ id: session.id }];
  expect(identifySandboxReadings(readings, [session], { [session.id]: [tab] })[0].title).toBe("Build logs");
  expect(identifySandboxReadings(readings, [session], {})[0].title).toBe("project");
});

it("uses the server title even when the client could infer a different name", () => {
  const named = { ...apiSandbox, ...repository, display_title: "Release verification" };
  const stale = { id: "stale", session_id: named.id, title: "Stale tab" } as TerminalResource;
  const [reading] = identifySandboxReadings([{ id: named.id }], [named], { [named.id]: [stale] });
  expect(reading.title).toBe(named.display_title);
  render(<WorkspaceSidebar {...sidebarProps(named)} />);
  expect(screen.getByRole("button", { name: /^API sandbox · Release verification:/ })).toBeVisible();
  render(<HeadlessSandboxView sandbox={named} onDelete={vi.fn()} />);
  expect(screen.getByRole("heading", { name: named.display_title })).toBeVisible();
});
