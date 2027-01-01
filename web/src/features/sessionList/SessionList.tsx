import "./sessionList.css";
import { IconFolderPlus } from "@tabler/icons-react";
import { Fragment, useId, useLayoutEffect, useRef, useState, type ReactNode } from "react";
import { ActivityIndicator, SessionActivityIndicator, tabPresentation } from "../../AgentStatus";
import { SandboxBadge } from "../../SandboxBadge";
import { ChevronDownIcon, ContainerIcon, PlusIcon } from "../../WorkspaceIcons";
import type { Repository, Session, TerminalResource } from "../../api";
import { apiSessionActivity, integrationUnverified, type RuntimeSource } from "../../headlessPresentation";
import { Button } from "../../ui/Button";
import { useDateTime } from "../../ui/DateTime";
import { useOwnerView } from "../account/OwnerViewProvider";
import { SidebarViewOptions } from "../account/SidebarViewOptions";
import type { PendingCreation } from "../new-sandbox/preferences";
import { maxSessionGroups, useSessionGroups } from "../sessionGroups";
import { UnreadCount, useShownUnread } from "../unread/UnreadCount";
import { sumUnread, unreadLabel } from "../unread/unread";
import { sectionActivity, type SessionSection } from "./sections";
import { useSessionListDrag } from "./useSessionListDrag";
import { focusSessionRow, type RowTarget } from "./focusSessionRow";
import { GroupMenu, GroupMenuContext, GroupName, MenuButton, newGroupName, openRowMenu, type Menu } from "./GroupActions";

function SessionRow({ sandbox, title, label, ariaLabel, tooltip, indicator, grouped, selected, onSelect, terminalID, badge, unread = 0 }: {
  sandbox: Session; title: string; label: string; indicator: ReactNode; grouped: boolean; selected: boolean;
  onSelect: () => void; terminalID?: string; badge?: ReactNode; unread?: number; ariaLabel?: string; tooltip?: string;
}) {
  return <div className={`session-row ${grouped ? "grouped-tab-row" : "flat-tab-row"}`}>
    <Button variant="secondary" className={`session-link tab-link${selected ? " active" : ""}`} aria-current={selected ? "page" : undefined} aria-label={ariaLabel ?? `${title}: ${label}`} title={tooltip} data-full-label={title} data-sandbox-id={sandbox.id} data-terminal-id={terminalID} onClick={onSelect}>
      {indicator}<span>{badge ? <span className="session-row-title"><strong dir="auto">{title}</strong>{badge}</span> : <strong>{title}</strong>}{grouped ? null : <SandboxBadge sandbox={sandbox} />}</span>
      <UnreadCount count={unread} />
    </Button>
    <MenuButton label={terminalID ? "Move sandbox" : "Move to group"} target={{ sessionID: sandbox.id, terminalID }} />
  </div>;
}

function HeadlessRow({ sandbox, unread, source, now, selected, onSelect }: {
  sandbox: Session; unread: number; source?: RuntimeSource; now: number; selected: boolean; onSelect: () => void;
}) {
  const { timeZone } = useDateTime();
  const view = apiSessionActivity(sandbox, source, now, timeZone);
  const title = sandbox.display_title;
  const name = sandbox.display_identity?.name;
  const integration = sandbox.session_integration;
  const messenger = integration === "mattermost" ? "Mattermost" : integration === "telegram" ? "Telegram" : undefined;
  const provider = integration === "api" ? "API" : messenger;
  const label = provider ? `${provider} sandbox` : "Sandbox";
  const verification = integration === "unknown" ? ` · ${integrationUnverified}` : "";
  const ariaLabel = `${label}${name ? ` ${name}` : ""}${verification} · ${title}: ${view.label}${unread ? ` · ${unreadLabel(unread)}` : ""}`;
  const origin = messenger
    ? <svg className="session-chat-mark" width="16" height="16" viewBox="0 0 24 24" fill="none"
        stroke="currentColor" strokeWidth="1.75" strokeLinejoin="round" aria-hidden="true">
      <path d="M6 4h12a3 3 0 0 1 3 3v7a3 3 0 0 1-3 3h-7l-6 4v-4a3 3 0 0 1-2-3V7a3 3 0 0 1 3-3Z" />
    </svg> : integration === "api" ? <small className="api-session-label">API</small> : undefined;
  return <section className="sandbox-group" data-sandbox-id={sandbox.id} data-sidebar-kind="api">
    <SessionRow sandbox={sandbox} title={title} label={view.label} ariaLabel={ariaLabel} tooltip={title}
      indicator={<SessionActivityIndicator view={view} />} grouped={false} selected={selected} onSelect={onSelect} badge={origin} unread={unread} />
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

function SectionLabel({ title, count, state, waiting, unread }: {
  title: string; count?: string; state: string; waiting: boolean; unread: number;
}) {
  const name = useRef<HTMLSpanElement>(null);
  const total = useRef<HTMLSpanElement>(null);
  useLayoutEffect(() => {
    const text = name.current;
    const sessions = total.current;
    if (!text || !sessions || (!state && !unread)) return;
    // Integer scrollWidth and clientWidth can match even when the last
    // character overflows by a fraction of a pixel.
    const range = document.createRange();
    range.selectNodeContents(text);
    const fit = () => {
      // Measure with both counts before dropping the less important one.
      sessions.hidden = false;
      const width = text.getBoundingClientRect().width;
      sessions.hidden = (unread > 0 || width < 72) && range.getBoundingClientRect().width > width;
    };
    fit();
    const observer = new ResizeObserver(fit);
    observer.observe(text.parentElement!);
    return () => {
      observer.disconnect();
      sessions.hidden = false;
    };
  }, [title, count, state, unread]);
  return <>
    <span ref={name} dir="auto">{title}</span>
    {count && <span ref={total}> · {count}</span>}
    {state && <span className={waiting ? "section-waiting" : undefined}> · {state}</span>}
    <UnreadCount count={unread} />
  </>;
}

export function SessionList({
  sandboxes, tabs, repositories, selectedSandbox, selectedTab, creation, grouped: groupPreference, inventoryReady,
  runtimeSource, now, cursors, pageLoads, pageErrors, onGrouped, onSelectCreation, onSelectSandbox, onSelectTab,
  onOpenTab, onLoadMore, onLoadMoreSessions, canOpenTab, navigate, onNew, children,
}: {
  onNew: () => void;
  children?: ReactNode;
  sandboxes: Session[];
  tabs: Record<string, TerminalResource[]>;
  repositories: Repository[];
  selectedSandbox: string | null;
  selectedTab: string | null;
  creation: PendingCreation | null;
  grouped: boolean;
  inventoryReady: boolean;
  runtimeSource?: RuntimeSource;
  now: number;
  cursors: Record<string, string>;
  pageLoads: Record<string, boolean>;
  pageErrors: Record<string, string>;
  onGrouped: (value: boolean) => void;
  onSelectCreation: () => boolean;
  onSelectSandbox: (sandbox: Session) => boolean;
  onSelectTab: (sandboxID: string, tabID: string) => boolean;
  onOpenTab: (sandbox: Session) => void;
  onLoadMore: (sandboxID: string) => void;
  onLoadMoreSessions: () => void;
  canOpenTab: (sandbox: Session) => boolean;
  navigate: (action: () => boolean | void, target?: "workspace" | "modal") => void;
}) {
  const projectID = useId();
  const navRef = useRef<HTMLElement>(null);
  const createRowRef = useRef<HTMLDivElement>(null);
  const viewSettings = useOwnerView();
  const { view, extended, available, setCollapsed } = viewSettings;
  const unreadIn = useShownUnread(selectedSandbox);
  const groupSettings = useSessionGroups();
  const { groups, status } = groupSettings;
  const myGroups = view.session_group === "groups";
  const loading = (!inventoryReady && !sandboxes.length) || (myGroups && status === "loading");
  const editable = status === "ready";
  const canCreate = editable && !loading && groups.length < maxSessionGroups;
  const createButtonEnabled = canCreate && runtimeSource?.connected !== false;
  const createTitle = groups.length >= maxSessionGroups ? `Up to ${maxSessionGroups} groups` : "New group";
  const [menu, setMenu] = useState<Menu>();
  const [editor, setEditor] = useState<RowTarget>();
  const restore = useRef<RowTarget | "created" | null>(null);
  const previousScroll = useRef(0);
  const beginCreate = (target: RowTarget = {}) => {
    previousScroll.current = navRef.current?.scrollTop ?? 0;
    setEditor(target);
  };
  const { sessions: visible, sections, creating, hidden, draggingSession, overNewGroup } = useSessionListDrag({
    sandboxes, repositories, groups, selectedSandbox, creatingID: creation?.sessionId,
    view: extended ? view : { ...view, show_automatic: true },
    navRef, createRowRef, groupSettings, beginCreate, editable: editable && !editor,
  });
  useLayoutEffect(() => {
    if (restore.current) {
      // The optimistic list appends a newly created group before this render.
      const target = restore.current === "created" ? { groupID: groups.at(-1)?.id } : restore.current;
      focusSessionRow(navRef.current, target, sections);
      restore.current = null;
    }
  });
  useLayoutEffect(() => {
    if (!myGroups || !editable || (menu && !menu.anchor.isConnected)) setMenu(undefined);
    if (!myGroups || (editor?.groupID && !groups.some(g => g.id === editor.groupID))) setEditor(undefined);
  }, [myGroups, editable, groups, menu, editor]);
  const closeMenu = (focus?: RowTarget) => {
    restore.current = focus ?? null;
    setMenu(undefined);
  };
  const finishName = (name?: string, blur = false) => {
    if (!editor) return;
    if (!blur) restore.current = editor;
    if (name && editable) {
      if (editor.groupID) groupSettings.rename(editor.groupID, name);
      else {
        if (!blur) restore.current = "created";
        groupSettings.create(name, editor.sessionID);
      }
    } else if (!editor.groupID) {
      navRef.current?.scrollTo({ top: previousScroll.current, behavior: "auto" });
    }
    setEditor(undefined);
  };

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
    const name = sandbox.display_title;
    const link = <Button variant="secondary" className={`session-link sandbox-link${selected ? " active" : ""}`}
      aria-current={selected ? "page" : undefined} onClick={() => navigate(() => onSelectSandbox(sandbox))} data-sandbox-id={sandbox.id} data-full-label={name}>
      <span><SandboxBadge sandbox={sandbox} className="sandbox-title-badge" />
        {unavailable ? <small>Unavailable after update</small> : !grouped ? <small>No open tabs</small> : null}
      </span>
    </Button>;
    return <section className="sandbox-group" key={sandbox.id} data-sandbox-id={sandbox.id}>
      <div className={grouped ? "sandbox-heading" : "session-row"}>
          {link}
          <MenuButton label="Move sandbox" target={{ sessionID: sandbox.id }} />
          {grouped && sandbox.status === "ready" && <Button variant="secondary" className="sandbox-add-tab"
            aria-label={openAllowed ? `Open tab in ${name}` : "Tab limit reached"}
            title={openAllowed ? "Open tab" : "Tab limit reached"} disabled={!openAllowed}
            onClick={() => navigate(() => onOpenTab(sandbox), "modal")}><PlusIcon /></Button>}
      </div>
      {grouped && <>
        {rows.length > 0 && <div className="tab-list">{rows}</div>}
        {!unavailable && cursors[sandbox.id] && <Button variant="secondary" className="open-tab-link" disabled={pageLoads[sandbox.id]}
          onClick={() => onLoadMore(sandbox.id)}>{pageLoads[sandbox.id] ? "Loading…" : pageErrors[sandbox.id] ? "Retry loading tabs" : "Load more tabs"}</Button>}
      </>}
    </section>;
  };
  const renderSection = (section: SessionSection, index: number) => {
    const { key, title, sessions, groupID } = section;
    const headingID = title ? projectID + "-" + index : undefined;
    const collapsed = Boolean(title && view.collapsed_sections?.includes(key));
    const activity = collapsed ? sectionActivity(sessions, tabs) : undefined;
    const count = sessions.length + (sessions.length === 1 ? " session" : " sessions");
    const state = activity?.waiting ? activity.waiting + " waiting" : activity?.active ? activity.active + " active" : "";
    const unread = collapsed ? sumUnread(sessions.map(unreadIn)) : 0;
    const label = collapsed ? [title, count, state, unread ? unreadLabel(unread) : ""].filter(Boolean).join(" · ") : title;
    const current = collapsed && sessions.some(s => s.id === selectedSandbox);
    return <section className="sidebar-project" key={key} aria-labelledby={headingID}
      data-group-id={groupID} data-other={key === "other" || undefined}>
      {groupID && editor?.groupID === groupID ? <GroupName rename initial={title!} onFinish={finishName} />
        : title && <h3 className="sidebar-project-title" id={headingID}>
          {!extended ? title : <>
            <button type="button" data-group-heading={groupID ? true : undefined} data-section-key={key}
              className={current ? "active" : ""} aria-expanded={!collapsed} title={label} aria-label={label}
              aria-disabled={!available} onClick={available ? () => setCollapsed(key, !collapsed) : undefined}>
              <ChevronDownIcon aria-hidden="true" />
              <SectionLabel title={title} count={collapsed ? count : undefined} state={state} waiting={Boolean(activity?.waiting)} unread={unread} />
            </button>
            {groupID && <MenuButton label="Group options" target={{ groupID }} />}
          </>}
        </h3>}
      {groupID && !collapsed && !sessions.length && <p className="empty-group">
        <span>Drag a session here</span><span>No sessions</span>
      </p>}
      {(collapsed ? sessions.filter(creating) : sessions).map(sandbox => sandbox.launch_mode === "headless"
        ? <HeadlessRow key={sandbox.id} sandbox={sandbox} unread={unreadIn(sandbox)} source={runtimeSource} now={now}
          selected={selectedSandbox === sandbox.id} onSelect={() => navigate(() => onSelectSandbox(sandbox))} />
        : renderTerminalSandbox(sandbox))}
    </section>;
  };

  return (
    <>
    <div className="session-create" ref={myGroups && createButtonEnabled ? createRowRef : null}
      data-drop-target={overNewGroup || undefined}>
      <button className="new-session" onClick={() => navigate(onNew, "modal")}><PlusIcon /><strong>New session</strong></button>
      {myGroups && <button type="button" data-new-group aria-label="New group" title={createTitle}
        aria-disabled={!createButtonEnabled} onClick={createButtonEnabled ? () => beginCreate() : undefined}>
        <IconFolderPlus aria-hidden="true" />
      </button>}
      {draggingSession && createButtonEnabled && <div className="new-group-target"><IconFolderPlus aria-hidden="true" />New group</div>}
    </div>
    {children}
    <nav ref={navRef} className="session-nav" aria-label="Sessions" onContextMenu={openRowMenu}
      onKeyDown={event => {
        if (event.key === "ContextMenu" || (event.shiftKey && event.key === "F10") || (event.ctrlKey && event.key === "Enter")) openRowMenu(event);
        if (event.target instanceof Element && event.target.closest(".sidebar-view-panel")) event.stopPropagation();
      }}>
      <div className="nav-heading"><SidebarViewOptions settings={viewSettings} />{canGroup && <Button variant="secondary" className={`group-toggle${grouped ? " active" : ""}`} aria-label="Group by sandbox" title="Group terminal tabs by sandbox" aria-pressed={grouped} onClick={() => onGrouped(!grouped)}><ContainerIcon /></Button>}</div>
      {loading ? <div className="empty-note" role="status" aria-label="Loading sessions">Loading sessions…</div> : null}
      {creation && (!creation.sessionId || (!grouped && !tabs[creation.sessionId]?.some((tab) => tab.operation_id === creation.initialOperation))) ? <section className="sandbox-group creation-group"><button className="session-link sandbox-link" onClick={() => navigate(onSelectCreation)}><span className={`status-dot ${creation.state === "failed" ? "failed" : "starting"}`} /><span><strong>New sandbox</strong><small>{creation.state === "failed" ? "Failed" : "Creating…"}</small></span></button></section> : null}
      {!loading && !sandboxes.length && !creation ? <p className="empty-note">No sandboxes yet</p> : null}
      {myGroups && groupSettings.error && <p className="sidebar-view-message" role="alert">{groupSettings.error}
        {status === "unavailable" && <button type="button" onClick={() => groupSettings.refresh()}>Retry</button>}
      </p>}
      {!loading && <GroupMenuContext.Provider value={myGroups && editable ? setMenu : undefined}>
        <div className="sidebar-projects">
          {sections.filter(section => section.key !== "other").map(renderSection)}
          {myGroups && editor && !editor.groupID && <GroupName initial={newGroupName(groups)} onFinish={finishName} />}
          {sections.at(-1)?.key === "other" && renderSection(sections[sections.length - 1], sections.length - 1)}
        </div>
      </GroupMenuContext.Provider>}
      {menu && <GroupMenu menu={menu} settings={groupSettings} close={closeMenu}
        edit={target => { closeMenu(); if (target.groupID) setEditor(target); else beginCreate(target); }} />}
      {!loading && !grouped && pageable ? <Button variant="secondary" className="open-tab-link load-more-sessions" disabled={Object.values(pageLoads).some(Boolean)} onClick={onLoadMoreSessions}>{Object.values(pageLoads).some(Boolean) ? "Loading…" : Object.values(pageErrors).some(Boolean) ? "Retry loading sessions" : "Load more sessions"}</Button> : null}
    </nav>
      {extended && (hidden > 0 || (view.show_automatic && sandboxes.some(s => s.service_controlled))) &&
        <div className="automatic-sessions">
          {!view.show_automatic && <span>{hidden} automatic hidden · </span>}
          <button type="button" aria-disabled={!available}
            onClick={available ? () => viewSettings.save({ show_automatic: !view.show_automatic }) : undefined}>
            {view.show_automatic ? "Hide automatic" : "Show"}
          </button>
        </div>}
    </>
  );
}
