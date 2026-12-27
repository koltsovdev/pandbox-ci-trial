import { Popover } from "@mantine/core";
import { lazy, Suspense, useEffect, useLayoutEffect, useRef, useState, type DragEvent } from "react";
import { DeleteSandboxMenuItem } from "./DeleteSandboxButton";
import { DeletionStatus } from "./DeletionStatus";
import { AGENTS, isAgentKind } from "./agents";
import { selectionLabels, useAgentCatalog } from "./agentCatalog";
import { api, type AgentCatalog, type Session } from './api';
import { filesFromTransfer, guardFileNavigation, isFileTransfer } from "./attachmentFiles";
import { SandboxBadge, SessionHeader } from './WorkspaceChrome';
import { PaperclipIcon } from "./WorkspaceIcons";
import { integrationUnverified } from './headlessPresentation';
import { apiSessionTitle, canRenameAPISession } from './sessionTitle';
import { useRecapSetting } from "./features/recap/useRecapSetting";
import { Button } from "./ui/Button";
import { DropOverlay } from "./ui/DropOverlay";
import { type RenameController } from "./ui/InlineTitleEditor";
import { SessionTitleMenu } from "./ui/SessionTitleMenu";
import { formatNumber } from "./ui/formatNumber";
import { FeedFilters, useFeedFilters } from "./features/conversationHistory/FeedFilters";
import { MessengerMenu } from "./features/messenger/MessengerMenu";
import { ConversationComposer } from "./features/conversationHistory/ConversationComposer";
import { outboxFor, type ConversationOutbox } from "./features/conversationHistory/outbox";
import type { TerminalVoice } from "./Terminal";
import { useConversationHistory } from "./features/conversationHistory/useConversationHistory";
import { useSessionConversation } from "./features/conversationHistory/useSessionConversation";
import { useFeedOpenAttempt } from "./features/conversationHistory/feedOpenTiming";
import { contextMeasurement, useConversationSnapshot } from "./features/conversationHistory/useConversationSnapshot";
import type { ConversationIntegration, ConversationParticipant } from "./features/conversationHistory/types";
import { aboutSandbox } from "./features/about-sandbox/AboutSandbox";
import type { WorkspaceCoordinator } from "./workspaceStream";
import "./features/conversationHistory/ConversationFeed.css";

const ConversationFeed = lazy(() => import("./features/conversationHistory/ConversationFeed")
  .then(module => ({ default: module.ConversationFeed })));

function currentSelection(participant: ConversationParticipant) {
  const { agent, selection, process } = participant;
  const current = selection?.generation === participant.generation && selection.execution_id === (process?.execution_id ?? participant.execution_id)
    ? selection : agent;
  return { kind: agent.kind, model: current.model ?? "", effort: current.effort ?? "" };
}

function ContextMeters({ participants, catalog }: { participants: ConversationParticipant[]; catalog: AgentCatalog }) {
  return <section className="headless-context-meters" aria-label="Context usage">
    {participants.map(participant => {
      const labels = selectionLabels(catalog, currentSelection(participant));
      const family = /\b(Astra|Sol|Opus|Sonnet|Haiku)\b/i.exec(labels.model)?.[0] ?? labels.model;
      const role = participant.role === "peer" ? "Peer" : "Primary";
      const label = [participants.length > 1 ? role : undefined, family || "Context"].filter(Boolean).join(" · ");
      const measurement = contextMeasurement(participant.context);
      const used = measurement ? formatNumber(measurement.used) : undefined;
      const limit = measurement?.base === undefined ? undefined : formatNumber(measurement.base);
      const baseLabel = participant.context?.percentage_base === "threshold" ? "compaction threshold" : "context window";
      const value = used === undefined ? "unknown" : `${used} / ${limit ?? "unknown"}`;
      const harness = isAgentKind(participant.agent.kind) ? AGENTS[participant.agent.kind].label : undefined;
      return <div className="headless-context-meter" key={participant.role}>
        <span title={[harness, labels.model, value, measurement?.percentage === undefined ? undefined : `${measurement.percentage}%`].filter(Boolean).join(" · ")}>{label} · {value}</span>
        {measurement?.base && <progress aria-label={`${role} ${baseLabel}`} aria-valuetext={`${used} of ${limit} tokens, ${measurement.percentage}%`}
          value={Math.min(measurement.used, measurement.base)} max={measurement.base} />}
      </div>;
    })}
  </section>;
}

function IntegrationStatus({ provider, participants, catalog, recap, setting, editable }: {
  provider: ConversationIntegration; participants?: ConversationParticipant[]; catalog: AgentCatalog;
  recap?: string; setting: ReturnType<typeof useRecapSetting>; editable: boolean;
}) {
  const name = provider === "mattermost" ? "Mattermost" : "Telegram";
  return <Popover position="bottom-end" offset={5} width={320} shadow="md" returnFocus
    classNames={{ dropdown: "headless-integration-status" }}>
    <Popover.Target>
      <Button appearance="editor" variant="link" className="headless-integration-trigger">{name} integration</Button>
    </Popover.Target>
    <Popover.Dropdown>
      <strong>{name} status</strong>
      {participants?.map(participant => {
        const selected = currentSelection(participant);
        const labels = selectionLabels(catalog, selected);
        const agent = isAgentKind(selected.kind) ? AGENTS[selected.kind].label : undefined;
        const role = participants.length > 1 ? participant.role === "peer" ? "Peer" : "Primary" : undefined;
        const usage = contextMeasurement(participant.context);
        const counts = usage?.base ? `${formatNumber(usage.used)} / ${formatNumber(usage.base)} tokens` : "Context unknown";
        return <p key={participant.role}>
          {[role, agent, labels.model, labels.effort, usage?.percentage === undefined ? undefined : `${usage.percentage}%`, counts].filter(Boolean).join(" · ")}
        </p>;
      })}
      {editable && <p role="status">{setting.enabled ? `Recap on${recap ? ` · ${recap}` : ""}` : "Recap off"}</p>}
    </Popover.Dropdown>
  </Popover>;
}

export function HeadlessSandboxView({ sandbox, workspace, onDelete, retained, historyId, onReturnToConversation, onDismiss, onRecapChanged, rename, onHistoryAvailable, conversationListVersion, workspaceGeneration, outboxes, voice }: {
  sandbox: Session; workspace?: WorkspaceCoordinator; onDelete: () => void; retained?: boolean; onDismiss?: () => void;
  historyId?: string; onReturnToConversation?: () => void;
  onRecapChanged?: (value: Session) => void;
  rename?: RenameController;
  onHistoryAvailable?: (sandbox: string) => void;
  conversationListVersion?: number;
  workspaceGeneration?: number;
  outboxes?: Map<string, ConversationOutbox>;
  voice?: TerminalVoice & { openIntegrations?: () => void };
}) {
  const localOutboxes = useRef(new Map<string, ConversationOutbox>());
  const title = apiSessionTitle(sandbox);
  const task = sandbox.task_description?.trim();
  const customTitle = Boolean(sandbox.title?.trim());
  const archive = historyId !== undefined;
  const readOnly = archive || retained;
  const renamer = !readOnly && canRenameAPISession(sandbox) ? rename : undefined;
  const [titleElement, setTitleElement] = useState<HTMLSpanElement | null>(null);
  const [titleClipped, setTitleClipped] = useState(false);
  const filesAvailable = !retained && !sandbox.deletion_phase && ["ready", "running"].includes(sandbox.status);
  const view = useSessionConversation(sandbox.id, historyId, onHistoryAvailable, conversationListVersion, workspaceGeneration);
  const resolution = view?.resolution;
  const conversationID = archive ? (resolution?.archiveAvailable ? historyId : undefined) : resolution?.current?.id;
  useFeedOpenAttempt(sandbox.id, !readOnly, conversationID, Boolean(resolution) && !conversationID);
  const history = useConversationHistory(conversationID, !readOnly);
  // Each conversation's draft and pending sends live here, above the feed and the composer,
  // so a remount or a conversation switch keeps them.
  const outbox = conversationID && !archive ? outboxFor(outboxes ?? localOutboxes.current, conversationID, sandbox.id) : undefined;
  const snapshot = useConversationSnapshot(conversationID, sandbox.id,
    archive ? undefined : history.history?.events, archive ? 0 : history.connections ?? 0);
  const filters = useFeedFilters(snapshot?.participants);
  const filter = history.history && <FeedFilters key={conversationID} {...filters} participants={snapshot?.participants} />;
  const messenger = !readOnly && snapshot?.status === "active" && !snapshot.service_controlled
    ? <MessengerMenu key={snapshot.id} snapshot={snapshot} repository={sandbox.repository_id} /> : undefined;
  useLayoutEffect(() => {
    if (!task || customTitle || !titleElement) return;
    const measure = () => setTitleClipped(titleElement.scrollWidth > titleElement.clientWidth);
    measure();
    if (typeof ResizeObserver === "undefined") return;
    const observer = new ResizeObserver(measure);
    observer.observe(titleElement);
    return () => observer.disconnect();
  }, [task, title, customTitle, titleElement]);
  const { catalog } = useAgentCatalog();
  const primary = snapshot?.participants.find(participant => participant.role === "primary");
  const labels = selectionLabels(catalog, primary ? currentSelection(primary) : sandbox.agent_selection);
  const editableRecap = !readOnly && !task && Boolean(onRecapChanged);
  const recapSetting = useRecapSetting(editableRecap && onRecapChanged
    ? { kind: "session", resource: sandbox, onSaved: onRecapChanged } : undefined);
  const recap = !task && !readOnly && sandbox.recap_enabled !== false
    ? sandbox.recap?.summary || (editableRecap ? "No recap yet" : undefined)
    : undefined;
  const provider = resolution?.current?.integration;
  const unknownIntegration = resolution?.current?.integration_unknown;
  const integration = archive ? undefined : provider
    ? <IntegrationStatus provider={provider} participants={snapshot?.participants} catalog={catalog}
        recap={recap} setting={recapSetting} editable={editableRecap} />
    : unknownIntegration ? integrationUnverified : resolution && !view?.problem && sandbox.session_integration === "api" ? "API" : undefined;
  const emptyMessage = resolution && (archive ? "This conversation is unavailable."
    : resolution.hasHistory ? "This sandbox has no current conversation."
    : sandbox.session_integration === "api" ? "This API session has no saved conversations." : "This sandbox has no saved conversations.");
  const ended = snapshot?.status === "stopped" || snapshot?.status === "failed";
  const writable = !readOnly && !view?.problem && !sandbox.deletion_phase && snapshot && !snapshot.service_controlled &&
    (snapshot.status === "active" || snapshot.status === "provisioning") && Boolean(primary);
  const dropTarget = writable && conversationID ? outbox : undefined;
  const overview = useRef<HTMLDivElement>(null);
  const dropPane = useRef<HTMLDivElement>(null);
  const [composerOverlay, setComposerOverlay] = useState<HTMLDivElement | null>(null);
  const [dragTarget, setDragTarget] = useState<Node>();
  useLayoutEffect(() => {
    const shell = overview.current;
    const viewport = window.visualViewport;
    if (!shell || !viewport || !composerOverlay) return;
    let editing = false;
    const sizeForKeyboard = (target: EventTarget | null) => {
      const focused = target instanceof HTMLTextAreaElement && composerOverlay.contains(target);
      const bottom = viewport.height + viewport.offsetTop;
      // The keyboard can still cover the composer after focus moves to the mic.
      editing = focused || (editing && bottom < window.innerHeight - 1);
      if (!editing || viewport.scale !== 1) {
        shell.style.removeProperty("--conversation-visible-height");
        return;
      }
      const visibleHeight = bottom - shell.getBoundingClientRect().top;
      shell.style.setProperty("--conversation-visible-height", `${Math.max(0, visibleHeight)}px`);
    };
    const sync = () => sizeForKeyboard(document.activeElement);
    const blur = (event: FocusEvent) => sizeForKeyboard(event.relatedTarget);
    sync();
    viewport.addEventListener("resize", sync);
    viewport.addEventListener("scroll", sync);
    composerOverlay.addEventListener("focusin", sync);
    composerOverlay.addEventListener("focusout", blur);
    return () => {
      viewport.removeEventListener("resize", sync);
      viewport.removeEventListener("scroll", sync);
      composerOverlay.removeEventListener("focusin", sync);
      composerOverlay.removeEventListener("focusout", blur);
      shell.style.removeProperty("--conversation-visible-height");
    };
  }, [composerOverlay]);
  useEffect(() => {
    setDragTarget(undefined);
    if (!dropTarget) return;
    const releaseFileNavigation = guardFileNavigation();
    const reset = () => setDragTarget(undefined);
    const events = ["drop", "dragend"] as const;
    for (const event of events) window.addEventListener(event, reset, true);
    window.addEventListener("blur", reset);
    return () => {
      for (const event of events) window.removeEventListener(event, reset, true);
      window.removeEventListener("blur", reset);
      releaseFileNavigation();
    };
  }, [dropTarget]);
  useEffect(() => {
    const pane = dropPane.current;
    if (!dropTarget || !pane || !dragTarget) return;
    const clearDetachedTarget = () => {
      if (pane.contains(dragTarget)) return false;
      setDragTarget(latest => latest === dragTarget ? undefined : latest);
      return true;
    };
    if (clearDetachedTarget()) return;
    const observer = new MutationObserver(clearDetachedTarget);
    observer.observe(pane, { childList: true, subtree: true });
    return () => observer.disconnect();
  }, [dropTarget, dragTarget]);
  const trackFileDrag = (event: DragEvent<HTMLDivElement>) => {
    if (!dropTarget || !isFileTransfer(event.dataTransfer) || !(event.target instanceof Node)) return;
    event.preventDefault();
    event.dataTransfer.dropEffect = "copy";
    setDragTarget(event.target);
  };
  return <div className="sandbox-overview headless-overview" ref={overview}>
    {!readOnly && <DeletionStatus sandbox={sandbox} />}
    <SessionHeader description={recap} repository={sandbox.repository_path || ''}
      headless={{ integration, context: !archive && snapshot?.participants.length ? <ContextMeters participants={snapshot.participants} catalog={catalog} /> : undefined }}
      title={<SessionTitleMenu id={sandbox.id} title={title} titleRef={setTitleElement} rename={renamer}
        recap={editableRecap ? recapSetting : undefined} messenger={messenger} filters={filter} filtersActive={filter ? filters.hidden.size > 0 : undefined}
        about={aboutSandbox(sandbox, workspace, snapshot?.participants.map(participant => ({ role: participant.role, ...currentSelection(participant) })), snapshot)}
        deleteAction={readOnly ? undefined : close => <DeleteSandboxMenuItem sandbox={sandbox}
          onDelete={() => { close(); onDelete(); }} />} />} metadata={<>
      <SandboxBadge sandbox={sandbox} className="header-sandbox-badge" />
      {!archive && <><span>Model: {labels.model || 'Model unavailable'}</span>
        <span>Effort: {labels.effort || 'Effort unavailable'}</span></>}
      {archive ? <span>Read-only history</span> : retained ? <span>Sandbox unavailable</span>
        : ended ? <span>{snapshot.status === "stopped" ? "Stopped" : "Failed"}</span> : null}
    </>} actions={retained
      ? <Button appearance="compact" variant="secondary" onClick={onDismiss}>Dismiss history</Button>
      : archive ? <Button appearance="compact" variant="secondary" onClick={onReturnToConversation}>Back to conversation</Button>
      : undefined} />
    {task && (customTitle || titleClipped) && <div className="overview-body headless-task-overflow" data-custom-title={customTitle || undefined}>
      <p className="session-recap" dir="auto" aria-hidden={customTitle ? undefined : true}>{task}</p>
    </div>}
    <div className="headless-workspace" ref={dropPane} onDragEnter={trackFileDrag} onDragOver={trackFileDrag}
      onDragLeave={event => {
        const source = event.target;
        setDragTarget(latest => latest === source ? undefined : latest);
      }}
      onDrop={event => {
        if (!dropTarget || !isFileTransfer(event.dataTransfer)) return;
        event.preventDefault();
        setDragTarget(undefined);
        dropTarget.attach(filesFromTransfer(event.dataTransfer).files);
      }}>
      <Suspense fallback={<p>Loading conversation…</p>}>
        <ConversationFeed sandbox={sandbox.id} active={filesAvailable} conversationID={conversationID} problem={view?.problem}
          emptyMessage={emptyMessage} state={history} outbox={outbox} composerOverlay={composerOverlay}
          participants={snapshot?.participants} hidden={filters.hidden} />
      </Suspense>
      {dropTarget && conversationID && <div className="headless-composer-overlay" ref={setComposerOverlay}>
        <ConversationComposer key={conversationID} id={conversationID}
          outbox={dropTarget} ready={Boolean(history.history)} voice={voice} />
      </div>}
      {dropTarget && dragTarget && <DropOverlay label="Drop files to attach" icon={<PaperclipIcon aria-hidden="true" />} />}
    </div>
    {!readOnly && sandbox.failure ? <p role="alert">{sandbox.failure}</p> : null}
  </div>;
}
