import { isAgentTab } from "./agents";
import { WorkspaceConnectionBadge, type ConnectionBadgeState } from "./WorkspaceConnectionBadge";
import { apiSessionTitle } from "./sessionTitle";
import { isUnfinishedCreation } from "./sessionProjection";
import {apiSessionActivity, integrationUnverified, type RuntimeSource} from "./headlessPresentation";
import { Button } from "./ui/Button";
import { useDateTime } from "./ui/DateTime";
import { useTitleRename, type RenameController } from "./ui/InlineTitleEditor";
import { useRecapSetting } from "./features/recap/useRecapSetting";
import { SessionTitleMenu } from "./ui/SessionTitleMenu";
import { aboutSandbox } from "./features/about-sandbox/AboutSandbox";
import { SandboxBadge } from "./SandboxBadge";
import type { WorkspaceCoordinator } from "./workspaceStream";
import "./features/recap/recap.css";
import "./features/questions/questions.css";
import { IconInbox } from "@tabler/icons-react";
import {
  Fragment,
  type CSSProperties,
  type ReactNode,
  type KeyboardEvent,
  type PointerEvent as ReactPointerEvent,
  type RefObject,
  useEffect,
  useId,
  useMemo,
  useRef,
} from "react";
import { ActivityIndicator, SessionActivityIndicator, tabPresentation } from "./AgentStatus";
import { api, type IntegrationStatus, type Owner, type OwnerView, type Repository, type Session, type TerminalResource } from "./api";
import type { PendingCreation } from "./features/new-sandbox/preferences";
import { ThemeToggle } from "./features/account/ThemeControls";
import { SubscriptionLimits } from "./features/subscription-limits/SubscriptionLimits";
import { useOwnerView } from "./features/account/OwnerViewProvider";
import { SidebarViewOptions } from "./features/account/SidebarViewOptions";
import { CloseIcon, ContainerIcon, GearIcon, MenuIcon, PlusIcon } from "./WorkspaceIcons";

async function requestTabTitle(id: string, title: string) {
  return (await api.renameTerminal(id, title)).terminal;
}

export function useTerminalRename(onChanged: (tab: TerminalResource) => void, scope = "default") {
  return useTitleRename(requestTabTitle, onChanged, scope);
}

export { SandboxBadge };

function repositoryLabel(sandbox: Session, repositories: Repository[]) {
  if (sandbox.repository_path) return sandbox.repository_path;
  if (!sandbox.repository_id) return "";
  return repositories.find((value) => String(value.id) === sandbox.repository_id)?.path_with_namespace ?? "";
}

type SidebarProject = {
  key: string;
  title?: string;
  sessions: Session[];
};

const projectOrder = new Intl.Collator("en", { sensitivity: "base", numeric: true });
// Terminal sandboxes are always solo; an API session reports its own mode.
const shownSessionMode = { pairs: "pair", solo: "solo" } as const satisfies
  Record<Exclude<OwnerView["session_show"], "all">, NonNullable<Session["session_mode"]>>;

function sidebarProjects(sandboxes: Session[], repositories: Repository[], group: boolean): SidebarProject[] {
  if (!group) return [{ key: "flat", sessions: sandboxes }];
  const known = new Map<string, SidebarProject>();
  const unavailable: SidebarProject = { key: "unavailable", title: "Repository unavailable", sessions: [] };
  const noRepository: SidebarProject = { key: "none", title: "No repository", sessions: [] };
  for (const sandbox of sandboxes) {
    const repository = repositoryLabel(sandbox, repositories);
    let project = repository ? known.get(repository) : sandbox.repository_id ? unavailable : noRepository;
    if (!project) {
      project = { key: `repository:${repository}`, title: repository, sessions: [] };
      known.set(repository, project);
    }
    project.sessions.push(sandbox);
  }
  const ordered = [...known.values()].sort((a, b) => projectOrder.compare(a.title ?? "", b.title ?? ""));
  return [...ordered, unavailable, noRepository].filter(project => project.sessions.length);
}

function sessionActivity(sandbox: Session) {
  return Date.parse(sandbox.last_activity_at ?? sandbox.created_at) || 0;
}

function sidebarSessionName(sandbox: Session) {
  return sandbox.launch_mode === "headless" ? apiSessionTitle(sandbox) : sandbox.display_identity?.name ?? "Sandbox";
}

function orderSidebarSessions(sessions: Session[], sort: NonNullable<OwnerView["session_sort"]>) {
  if (sort === "name") return [...sessions].sort((a, b) => projectOrder.compare(
    sidebarSessionName(a), sidebarSessionName(b),
  ));
  // Keep API rows ahead of terminal rows when their timestamps tie.
  return [...sessions].sort((a, b) => sessionActivity(b) - sessionActivity(a) ||
    Number(a.launch_mode !== "headless") - Number(b.launch_mode !== "headless"));
}

function SessionRow({ sandbox, title, label, ariaLabel, tooltip, indicator, grouped, selected, onSelect, terminalID, badge }: {
  sandbox: Session; title: string; label: string; indicator: ReactNode; grouped: boolean; selected: boolean;
  onSelect: () => void; terminalID?: string; badge?: ReactNode; ariaLabel?: string; tooltip?: string;
}) {
  return <div className={`session-row ${grouped ? "grouped-tab-row" : "flat-tab-row"}`}>
    <Button variant="secondary" className={`session-link tab-link${selected ? " active" : ""}`} aria-current={selected ? "page" : undefined} aria-label={ariaLabel ?? `${title}: ${label}`} title={tooltip} data-full-label={title} data-terminal-id={terminalID} onClick={onSelect}>
      {indicator}<span>{badge ? <span className="session-row-title"><strong dir="auto">{title}</strong>{badge}</span> : <strong>{title}</strong>}{grouped ? null : <SandboxBadge sandbox={sandbox} />}</span>
    </Button>
  </div>;
}

function HeadlessRow({ sandbox, source, now, selected, onSelect }: {
  sandbox: Session; source?: RuntimeSource; now: number; selected: boolean; onSelect: () => void;
}) {
  const { timeZone } = useDateTime();
  const view = apiSessionActivity(sandbox, source, now, timeZone);
  const title = apiSessionTitle(sandbox);
  const name = sandbox.display_identity?.name;
  const integration = sandbox.session_integration;
  const messenger = integration === "mattermost" ? "Mattermost" : integration === "telegram" ? "Telegram" : undefined;
  const provider = integration === "api" ? "API" : messenger;
  const label = provider ? `${provider} sandbox` : "Sandbox";
  const verification = integration === "unknown" ? ` · ${integrationUnverified}` : "";
  const ariaLabel = `${label}${name ? ` ${name}` : ""}${verification} · ${title}: ${view.label}`;
  const origin = messenger
    ? <svg className="session-chat-mark" width="16" height="16" viewBox="0 0 24 24" fill="none"
        stroke="currentColor" strokeWidth="1.75" strokeLinejoin="round" aria-hidden="true">
      <path d="M6 4h12a3 3 0 0 1 3 3v7a3 3 0 0 1-3 3h-7l-6 4v-4a3 3 0 0 1-2-3V7a3 3 0 0 1 3-3Z" />
    </svg> : integration === "api" ? <small className="api-session-label">API</small> : undefined;
  return <section className="sandbox-group" data-sandbox-id={sandbox.id} data-sidebar-kind="api">
    <SessionRow sandbox={sandbox} title={title} label={view.label} ariaLabel={ariaLabel} tooltip={title}
      indicator={<SessionActivityIndicator view={view} />} grouped={false} selected={selected} onSelect={onSelect} badge={origin} />
  </section>;
}

function TabRow({ sandbox, tab, grouped, selected, now, onSelect }: {
  sandbox: Session;
  tab: TerminalResource;
  grouped: boolean;
  selected: boolean;
  now: number;
  onSelect: () => void;
}) {
  const view = tabPresentation(tab, now);
  return <SessionRow sandbox={sandbox} title={tab.title} label={view.label} grouped={grouped} selected={selected}
    onSelect={onSelect} terminalID={tab.id} indicator={<ActivityIndicator tab={tab} now={now} />} />;
}

const minSidebarWidth = 224;
const maxSidebarWidth = 480;

export function clampSidebarWidth(width: number) {
  return Math.max(minSidebarWidth, Math.min(maxSidebarWidth, window.innerWidth - 320, width));
}

export function WorkspaceSidebar({ owner, sandboxes, tabs, repositories, selectedSandbox, selectedTab, settingsSelected, creation, grouped: groupPreference, inventoryReady, connectionBadge, integrations, runtimeSource, now, cursors, pageLoads, pageErrors, width, mobileOpen, blocked, questions, onWidth, onWidthCommit, onGrouped, onNew, onSettings, onSelectCreation, onSelectSandbox, onSelectTab, onOpenTab, onLoadMore, onLoadMoreSessions, canOpenTab, onHideMobile, onNavigate }: {
  owner: Owner;
  sandboxes: Session[];
  tabs: Record<string, TerminalResource[]>;
  repositories: Repository[];
  selectedSandbox: string | null;
  selectedTab: string | null;
  settingsSelected: boolean;
  creation: PendingCreation | null;
  grouped: boolean;
  inventoryReady: boolean;
  connectionBadge?: ConnectionBadgeState;
  integrations?: IntegrationStatus;
  runtimeSource?: RuntimeSource;
  now: number;
  cursors: Record<string, string>;
  pageLoads: Record<string, boolean>;
  pageErrors: Record<string, string>;
  width: number;
  mobileOpen: boolean;
  blocked: boolean;
  /** Set while an agent can put questions to the owner. */
  questions?: { count: number; selected: boolean; onSelect: () => boolean };
  onWidth: (value: number) => void;
  onWidthCommit?: (value: number) => void;
  onGrouped: (value: boolean) => void;
  onNew: () => void;
  onSettings: () => boolean;
  onSelectCreation: () => boolean;
  onSelectSandbox: (sandbox: Session) => boolean;
  onSelectTab: (sandboxID: string, tabID: string) => boolean;
  onOpenTab: (sandbox: Session) => void;
  onLoadMore: (sandboxID: string) => void;
  onLoadMoreSessions: () => void;
  canOpenTab: (sandbox: Session) => boolean;
  onHideMobile: () => void;
  onNavigate: (target: "workspace" | "modal") => void;
}) {
  const mobileClose = useRef<HTMLButtonElement>(null);
  const projectID = useId();
  useEffect(() => { if (mobileOpen) mobileClose.current?.focus(); }, [mobileOpen]);
  const navigate = (action: () => boolean | void, target: "workspace" | "modal" = "workspace") => {
    if (action() !== false) onNavigate(target);
  };
  const drag = useRef<{ pointerID: number; ownerID: string; lastX: number; appliedWidth?: number } | null>(null);
  useEffect(() => () => {
    if (drag.current) document.documentElement.classList.remove("resizing-sidebar");
  }, []);
  const startResize = (event: ReactPointerEvent<HTMLDivElement>) => {
    if (window.innerWidth <= 760 || event.button !== 0 || drag.current) return;
    event.currentTarget.setPointerCapture(event.pointerId);
    drag.current = { pointerID: event.pointerId, ownerID: owner.id, lastX: event.clientX };
    document.documentElement.classList.add("resizing-sidebar");
  };
  const resize = (event: ReactPointerEvent<HTMLDivElement>) => {
    const active = drag.current;
    if (!active || active.pointerID !== event.pointerId || active.ownerID !== owner.id || active.lastX === event.clientX) return;
    active.lastX = event.clientX;
    const next = clampSidebarWidth(event.clientX);
    if (next === (active.appliedWidth ?? width)) return;
    active.appliedWidth = next;
    onWidth(next);
  };
  const stopResize = (event: ReactPointerEvent<HTMLDivElement>) => {
    const active = drag.current;
    if (!active || active.pointerID !== event.pointerId) return;
    drag.current = null;
    if (event.currentTarget.hasPointerCapture(event.pointerId)) event.currentTarget.releasePointerCapture(event.pointerId);
    document.documentElement.classList.remove("resizing-sidebar");
    return active;
  };
  const commitResize = (event: ReactPointerEvent<HTMLDivElement>) => {
    const active = stopResize(event);
    if (active?.ownerID === owner.id && active.appliedWidth !== undefined) onWidthCommit?.(active.appliedWidth);
  };
  const resizeWithKey = (event: KeyboardEvent<HTMLDivElement>) => {
    if (window.innerWidth <= 760 || (event.key !== "ArrowLeft" && event.key !== "ArrowRight")) return;
    event.preventDefault();
    const next = clampSidebarWidth(width + (event.key === "ArrowLeft" ? -16 : 16));
    onWidth(next);
    onWidthCommit?.(next);
  };
  const viewSettings = useOwnerView();
  const { group_by_repository, session_sort, session_show } = viewSettings.view;
  const creatingID = creation?.sessionId;
  const visible = useMemo(() => sandboxes.filter(sandbox => {
    if (session_show === "all" || sandbox.id === creatingID || isUnfinishedCreation(sandbox)) return true;
    const mode = sandbox.launch_mode === "headless" ? sandbox.session_mode : shownSessionMode.solo;
    return !mode || mode === shownSessionMode[session_show];
  }), [sandboxes, session_show, creatingID]);
  const hasUnknownModes = session_show !== "all" && visible.some(sandbox =>
    sandbox.launch_mode === "headless" && !sandbox.session_mode);
  const projects = useMemo(() => visible.length ? sidebarProjects(visible, repositories, group_by_repository)
    .map(project => ({ ...project, sessions: orderSidebarSessions(project.sessions, session_sort) })) : [],
  [visible, repositories, group_by_repository, session_sort]);
  const canGroup = visible.some(sandbox => sandbox.launch_mode !== "headless");
  const grouped = canGroup && groupPreference;
  const pageable = visible.some(sandbox => sandbox.launch_mode !== "headless" && !sandbox.incompatibility && cursors[sandbox.id]);
  const renderTerminalSandbox = (sandbox: Session) => {
    const unavailable = Boolean(sandbox.incompatibility);
    const rows = (unavailable ? [] : tabs[sandbox.id] ?? []).map(tab => (
      <TabRow key={tab.id} sandbox={sandbox} tab={tab} grouped={grouped} selected={selectedTab === tab.id}
        now={now} onSelect={() => navigate(() => onSelectTab(sandbox.id, tab.id))} />
    ));
    if (!grouped && rows.length) return <Fragment key={sandbox.id}>{rows}</Fragment>;

    const selected = selectedSandbox === sandbox.id && (!grouped || !selectedTab || unavailable);
    const openAllowed = sandbox.status === "ready" && canOpenTab(sandbox);
    const name = sandbox.display_identity?.name ?? "Sandbox";
    const link = <Button variant="secondary" className={`session-link sandbox-link${selected ? " active" : ""}`}
      aria-current={selected ? "page" : undefined} onClick={() => navigate(() => onSelectSandbox(sandbox))} data-full-label={name}>
      <span><SandboxBadge sandbox={sandbox} className="sandbox-title-badge" />
        {unavailable ? <small>Unavailable after update</small> : !grouped ? <small>No open tabs</small> : null}
      </span>
    </Button>;
    return <section className="sandbox-group" key={sandbox.id} data-sandbox-id={sandbox.id}>
      {grouped ? <>
        <div className="sandbox-heading">
          {link}
          {sandbox.status === "ready" && <Button variant="secondary" className="sandbox-add-tab"
            aria-label={openAllowed ? `Open tab in ${name}` : "Tab limit reached"}
            title={openAllowed ? "Open tab" : "Tab limit reached"} disabled={!openAllowed}
            onClick={() => navigate(() => onOpenTab(sandbox), "modal")}><PlusIcon /></Button>}
        </div>
        {rows.length > 0 && <div className="tab-list">{rows}</div>}
        {!unavailable && cursors[sandbox.id] && <Button variant="secondary" className="open-tab-link" disabled={pageLoads[sandbox.id]}
          onClick={() => onLoadMore(sandbox.id)}>{pageLoads[sandbox.id] ? "Loading…" : pageErrors[sandbox.id] ? "Retry loading tabs" : "Load more tabs"}</Button>}
      </> : link}
    </section>;
  };
  return <aside id="workspace-sidebar" className={`sidebar${mobileOpen ? " mobile-menu-open" : ""}`} aria-label="Primary navigation" inert={blocked || undefined} style={{ "--sidebar-width": `${width}px` } as CSSProperties}>
    <div className="sidebar-header"><div className="brand"><span className="brand-mark"><WorkspaceConnectionBadge state={connectionBadge ?? null} /></span><strong>Pandbox</strong></div><button ref={mobileClose} className="mobile-menu-close" aria-label="Hide menu" title="Hide menu" onClick={onHideMobile}><CloseIcon /></button></div>
    <button className="new-session" onClick={() => navigate(onNew, "modal")}><PlusIcon /><strong>New session</strong></button>
    {questions && <button className="questions-link" aria-current={questions.selected ? "page" : undefined}
      aria-label={questions.count > 0 ? `Questions, ${questions.count} open` : "Questions"} onClick={() => navigate(questions.onSelect)}>
      <IconInbox aria-hidden="true" /><span>Questions</span>
      {questions.count > 0 && <span className="questions-count" aria-hidden="true">{questions.count}</span>}
    </button>}
    <nav className="session-nav" aria-label="Sessions">
      <div className="nav-heading"><SidebarViewOptions settings={viewSettings} />{canGroup && <Button variant="secondary" className={`group-toggle${grouped ? " active" : ""}`} aria-label="Group by sandbox" title="Group terminal tabs by sandbox" aria-pressed={grouped} onClick={() => onGrouped(!grouped)}><ContainerIcon /></Button>}</div>
      {!inventoryReady && !sandboxes.length ? <div className="loading-row" role="status" aria-label="Loading sessions"><span /><span /></div> : null}
      {creation && (!creation.sessionId || (!grouped && !tabs[creation.sessionId]?.some((tab) => tab.operation_id === creation.initialOperation))) ? <section className="sandbox-group creation-group"><button className="session-link sandbox-link" onClick={() => navigate(onSelectCreation)}><span className={`status-dot ${creation.state === "failed" ? "failed" : "starting"}`} /><span><strong>New sandbox</strong><small>{creation.state === "failed" ? "Failed" : "Creating…"}</small></span></button></section> : null}
      {inventoryReady && !sandboxes.length && !creation ? <p className="empty-note">No sandboxes yet</p> : null}
      {hasUnknownModes ? <p className="empty-note" role="status">Sessions with unverified modes remain visible.</p> : null}
      {sandboxes.length > 0 && !visible.length && !creation
        ? <p className="empty-note">{session_show === "pairs" ? "No pair sessions" : "No solo sessions"}</p> : null}
      {projects.length > 0 && <div className="sidebar-projects">
        {projects.map((project, index) => {
          const headingID = project.title ? `${projectID}-${index}` : undefined;
          return <section className="sidebar-project" key={project.key} aria-labelledby={headingID}>
            {project.title && <h3 className="sidebar-project-title" id={headingID} title={project.title}>{project.title}</h3>}
            {project.sessions.map(sandbox => sandbox.launch_mode === "headless"
              ? <HeadlessRow key={sandbox.id} sandbox={sandbox}
                source={runtimeSource} now={now} selected={selectedSandbox === sandbox.id}
                onSelect={() => navigate(() => onSelectSandbox(sandbox))} />
              : renderTerminalSandbox(sandbox))}
          </section>;
        })}
      </div>}
      {!grouped && pageable ? <Button variant="secondary" className="open-tab-link load-more-sessions" disabled={Object.values(pageLoads).some(Boolean)} onClick={onLoadMoreSessions}>{Object.values(pageLoads).some(Boolean) ? "Loading…" : Object.values(pageErrors).some(Boolean) ? "Retry loading sessions" : "Load more sessions"}</Button> : null}
    </nav>
    <div className="sidebar-footer">
      <ThemeToggle />
      {integrations && <SubscriptionLimits integrations={integrations} />}
      <button className={`session-link settings-link${settingsSelected ? " active" : ""}`} aria-label={`Settings${owner.mfa_enabled ? "" : " — Two-factor authentication is not enabled"}`} onClick={() => navigate(onSettings)}><GearIcon />{owner.mfa_enabled ? null : <span className="security-warning" role="img" aria-label="Two-factor authentication is not enabled">!</span>}</button>
    </div>
    <div className="sidebar-resize-handle" role="separator" aria-label="Resize sidebar" aria-orientation="vertical" aria-valuemin={minSidebarWidth} aria-valuemax={maxSidebarWidth} aria-valuenow={width} tabIndex={0} onPointerDown={startResize} onPointerMove={resize} onPointerUp={commitResize} onPointerCancel={stopResize} onLostPointerCapture={stopResize} onKeyDown={resizeWithKey} />
  </aside>;
}

export function MobileMenuButton({ open, disabled, buttonRef, connectionBadge, onOpen }: { open: boolean; connectionBadge?: ConnectionBadgeState; disabled?: boolean; buttonRef?: RefObject<HTMLButtonElement | null>; onOpen: () => void }) {
  return <button ref={buttonRef} className="mobile-menu-button workspace-menu-button" aria-label="Open navigation" aria-controls="workspace-sidebar" aria-expanded={open} disabled={disabled} onClick={onOpen}><MenuIcon /><WorkspaceConnectionBadge state={connectionBadge ?? null} /></button>;
}

export function TerminalHeader({ tab, sandbox, workspace, repository, now, rename, closing, error, actionsId, onClose, onForceClose, onRecapChanged }: {
  tab: TerminalResource;
  sandbox?: Session;
  workspace?: WorkspaceCoordinator;
  repository: string;
  now: number;
  rename: RenameController;
  closing: boolean;
  error?: string;
  actionsId?: string;
  onClose: () => void;
  onForceClose?: () => void;
  onRecapChanged?: (value: TerminalResource) => void;
}) {
  const view = tabPresentation(tab, now);
  const cleanupUnconfirmed = view.label === "Cleanup unconfirmed";
  const showRecap = isAgentTab(tab) && !sandbox?.task_description;
  const setting = useRecapSetting(showRecap && onRecapChanged
    ? { kind: "terminal", resource: tab, onSaved: onRecapChanged } : undefined);
  const description = sandbox?.task_description || (showRecap && tab.recap_enabled !== false ? tab.recap?.summary : undefined);
  return <SessionHeader description={description} descriptionBelow={showRecap && Boolean(onRecapChanged)}
    repository={repository} error={error || (cleanupUnconfirmed ? "Process cleanup is not confirmed. You can retry Force close." : undefined)}
    title={<SessionTitleMenu id={tab.id} title={tab.title} rename={rename} recap={showRecap && onRecapChanged ? setting : undefined}
      about={sandbox && aboutSandbox(sandbox, workspace)} />} metadata={<>
        {sandbox ? <SandboxBadge sandbox={sandbox} className="header-sandbox-badge" /> : null}
        {isAgentTab(tab) ? <><span>Model: {view.model}</span><span>Effort: {view.effort === "default" ? "Default" : view.effort}</span></> : null}
        <span className={`runtime-status${view.stale ? " stale" : ""}`}><ActivityIndicator tab={tab} now={now} /><span>{isAgentTab(tab) ? view.label : tab.state === "running" ? "Terminal" : view.label}</span></span>
      </>} actions={<><div id={actionsId} className="terminal-header-input-actions" /><button className="close-tab-button" disabled={closing} onClick={onClose}><CloseIcon /><span>{closing ? cleanupUnconfirmed ? "Cleanup unconfirmed" : "Closing…" : "Close tab"}</span></button>{closing && onForceClose ? <button className="close-tab-button" onClick={onForceClose}>Force close</button> : null}</>} />;
}

export function SessionHeader({ title, repository, metadata, actions, error, description, descriptionBelow, headless }: {
  description?: string; descriptionBelow?: boolean; title: ReactNode; repository: string;
  metadata: ReactNode; actions?: ReactNode; error?: string; headless?: { progress?: ReactNode; integration: ReactNode; agents: ReactNode; state?: string };
}) {
  const repositoryLabel = <small className="header-repository">{repository || "Repository unavailable"}</small>;
  return <header>
    <div className="terminal-header">
      <div className="terminal-heading">
        {title}
        {!headless && <>{repositoryLabel}<div className="terminal-metadata">{metadata}</div></>}
        {!headless && !descriptionBelow && description ? <p className="session-recap">{description}</p> : null}
        {error ? <small className="rename-error" role="alert">{error}</small> : null}
      </div>
      {actions && <div className="terminal-header-actions">{actions}</div>}
    </div>
    {headless && <div className="headless-header-context">
      <div className="terminal-metadata headless-header-origin" data-state={headless.state}>
        {metadata}{headless.progress || repositoryLabel}
        {typeof headless.integration === "string" ? <small className="header-repository">{headless.integration}</small> : headless.integration}
        {headless.state && <span>{headless.state}</span>}
      </div>
      {headless.agents}
    </div>}
    {(headless || descriptionBelow) && description ? <div className="session-summary-row">
      <p className="session-recap">{description}</p>
    </div> : null}
  </header>;
}
