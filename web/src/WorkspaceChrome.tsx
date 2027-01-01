import { isAgentTab } from "./agents";
import { WorkspaceConnectionBadge, type ConnectionBadgeState } from "./WorkspaceConnectionBadge";
import { useUnreadElsewhere } from "./features/unread/UnreadCount";
import { SessionList } from "./features/sessionList/SessionList";
import {integrationUnverified, type RuntimeSource} from "./headlessPresentation";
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
  type CSSProperties,
  type ReactNode,
  type KeyboardEvent,
  type PointerEvent as ReactPointerEvent,
  type RefObject,
  useEffect,
  useRef,
} from "react";
import { ActivityIndicator, tabPresentation } from "./AgentStatus";
import { api, type IntegrationStatus, type Owner, type Repository, type Session, type TerminalResource } from "./api";
import type { PendingCreation } from "./features/new-sandbox/preferences";
import { ThemeToggle } from "./features/account/ThemeControls";
import { SubscriptionLimits } from "./features/subscription-limits/SubscriptionLimits";
import { CloseIcon, GearIcon, MenuIcon } from "./WorkspaceIcons";

async function requestTabTitle(id: string, title: string) {
  return (await api.renameTerminal(id, title)).terminal;
}

export function useTerminalRename(onChanged: (tab: TerminalResource) => void, scope = "default") {
  return useTitleRename(requestTabTitle, onChanged, scope);
}

export { SandboxBadge };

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
  return <aside id="workspace-sidebar" className={`sidebar${mobileOpen ? " mobile-menu-open" : ""}`} aria-label="Primary navigation" inert={blocked || undefined} style={{ "--sidebar-width": `${width}px` } as CSSProperties}>
    <div className="sidebar-header"><div className="brand"><span className="brand-mark"><WorkspaceConnectionBadge state={connectionBadge ?? null} /></span><strong>Pandbox</strong></div><button ref={mobileClose} className="mobile-menu-close" aria-label="Hide menu" title="Hide menu" onClick={onHideMobile}><CloseIcon /></button></div>
    <SessionList navigate={navigate} onNew={onNew}
      sandboxes={sandboxes} tabs={tabs} repositories={repositories} selectedSandbox={selectedSandbox} selectedTab={selectedTab}
      creation={creation} grouped={groupPreference} inventoryReady={inventoryReady} runtimeSource={runtimeSource} now={now}
      cursors={cursors} pageLoads={pageLoads} pageErrors={pageErrors} onGrouped={onGrouped} onSelectCreation={onSelectCreation}
      onSelectSandbox={onSelectSandbox} onSelectTab={onSelectTab} onOpenTab={onOpenTab}
      onLoadMore={onLoadMore} onLoadMoreSessions={onLoadMoreSessions} canOpenTab={canOpenTab}>
      {questions && <button className="questions-link" aria-current={questions.selected ? "page" : undefined}
        aria-label={questions.count > 0 ? `Questions, ${questions.count} open` : "Questions"} onClick={() => navigate(questions.onSelect)}>
        <IconInbox aria-hidden="true" /><span>Questions</span>
        {questions.count > 0 && <span className="questions-count" aria-hidden="true">{questions.count}</span>}
      </button>}
    </SessionList>
    <div className="sidebar-footer">
      <ThemeToggle />
      {integrations && <SubscriptionLimits integrations={integrations} />}
      <button className={`session-link settings-link${settingsSelected ? " active" : ""}`} aria-label={`Settings${owner.mfa_enabled ? "" : " — Two-factor authentication is not enabled"}`} onClick={() => navigate(onSettings)}><GearIcon />{owner.mfa_enabled ? null : <span className="security-warning" role="img" aria-label="Two-factor authentication is not enabled">!</span>}</button>
    </div>
    <div className="sidebar-resize-handle" role="separator" aria-label="Resize sidebar" aria-orientation="vertical" aria-valuemin={minSidebarWidth} aria-valuemax={maxSidebarWidth} aria-valuenow={width} tabIndex={0} onPointerDown={startResize} onPointerMove={resize} onPointerUp={commitResize} onPointerCancel={stopResize} onLostPointerCapture={stopResize} onKeyDown={resizeWithKey} />
  </aside>;
}

export function MobileMenuButton({ open, disabled, buttonRef, connectionBadge, sessions = [], selectedSandbox = null, onOpen }: {
  open: boolean; connectionBadge?: ConnectionBadgeState; disabled?: boolean; buttonRef?: RefObject<HTMLButtonElement | null>;
  sessions?: Session[]; selectedSandbox?: string | null; onOpen: () => void;
}) {
  const unread = useUnreadElsewhere(sessions, selectedSandbox);
  return <button ref={buttonRef} className="mobile-menu-button workspace-menu-button" aria-label={unread ? "Open navigation, unread messages" : "Open navigation"} aria-controls="workspace-sidebar" aria-expanded={open} disabled={disabled} onClick={onOpen}>
    <MenuIcon />{unread && <span className="menu-unread-dot" aria-hidden="true" />}<WorkspaceConnectionBadge state={connectionBadge ?? null} />
  </button>;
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
