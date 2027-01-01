import { lazySection } from "./lazySection";
import { Popover } from "@mantine/core";
import { Suspense, useEffect, useLayoutEffect, useRef, useState, useSyncExternalStore, type DragEvent } from "react";
import { DeleteSandboxMenuItem } from "./DeleteSandboxButton";
import { DeletionStatus } from "./DeletionStatus";
import { ErrorText } from "./StatusText";
import { useAgentCatalog } from "./agentCatalog";
import { api, type AgentCatalog, type Session } from './api';
import { filesFromTransfer, guardFileNavigation, isFileTransfer } from "./attachmentFiles";
import { SandboxBadge, SessionHeader } from './WorkspaceChrome';
import { PaperclipIcon } from "./WorkspaceIcons";
import { integrationUnverified } from './headlessPresentation';
import { canRenameAPISession } from './sessionTitle';
import { useRecapSetting } from "./features/recap/useRecapSetting";
import { useOwnerView } from "./features/account/OwnerViewProvider";
import { Button } from "./ui/Button";
import { DropOverlay } from "./ui/DropOverlay";
import { type RenameController } from "./ui/InlineTitleEditor";
import { SessionTitleMenu } from "./ui/SessionTitleMenu";
import { FeedFilters, useFeedFilters } from "./features/conversationHistory/FeedFilters";
import { MessengerMenu } from "./features/messenger/MessengerMenu";
import { ConversationComposer } from "./features/conversationHistory/ConversationComposer";
import { creationStage } from "./features/new-sandbox/CreationWorkspace";
import { isUnfinishedCreation } from "./sessionProjection";
import { outboxFor, sendAvailability, SendAvailability, type ConversationOutbox } from "./features/conversationHistory/outbox";
import type { TerminalVoice } from "./Terminal";
import { agentRows, ConversationAgents, currentSelection } from "./features/conversationHistory/ConversationAgents";
import { useConversationHistory } from "./features/conversationHistory/useConversationHistory";
import { useSessionConversation } from "./features/conversationHistory/useSessionConversation";
import { useFeedOpenAttempt } from "./features/conversationHistory/feedOpenTiming";
import { useConversationSnapshot } from "./features/conversationHistory/useConversationSnapshot";
import type { ConversationIntegration, ConversationParticipant } from "./features/conversationHistory/types";
import { aboutSandbox } from "./features/about-sandbox/AboutSandbox";
import type { WorkspaceCoordinator } from "./workspaceStream";
import "./features/conversationHistory/ConversationFeed.css";

const ConversationFeed = lazySection("ConversationFeed", async () =>
  (await import("./features/conversationHistory/ConversationFeed")).ConversationFeed);

function IntegrationStatus({ provider, participants, catalog, recap, setting, editable }: {
  provider: ConversationIntegration; participants?: ConversationParticipant[]; catalog: AgentCatalog;
  recap?: string; setting: ReturnType<typeof useRecapSetting>; editable: boolean;
}) {
  const name = provider === "mattermost" ? "Mattermost" : "Telegram";
  return <Popover position="bottom-end" offset={5} width={320} shadow="md" trapFocus returnFocus
    classNames={{ dropdown: "headless-status-popover" }}>
    <Popover.Target>
      <Button appearance="editor" variant="link" className="headless-integration-trigger">{name} integration</Button>
    </Popover.Target>
    <Popover.Dropdown>
      <strong>{name} status</strong>
      {participants && agentRows(catalog, participants).map(({ identity, measurement, usage }, index) => <p key={index}>
        {[identity, measurement?.percentage === undefined ? undefined : `${measurement.percentage}%`, usage].filter(Boolean).join(" · ")}
      </p>)}
      {editable && <p role="status">{setting.enabled ? `Recap on${recap ? ` · ${recap}` : ""}` : "Recap off"}</p>}
    </Popover.Dropdown>
  </Popover>;
}

export function HeadlessSandboxView({ sandbox, initial, workspace, onDelete, onCancelCreation, historyId, onReturnToConversation, onRecapChanged, rename, conversationListVersion, workspaceGeneration, outboxes, voice }: {
  sandbox: Session; initial?: boolean; workspace?: WorkspaceCoordinator; onDelete: () => void;
  onCancelCreation?: () => Promise<boolean | "ready">;
  historyId?: string; onReturnToConversation?: () => void;
  onRecapChanged?: (value: Session) => void;
  rename?: RenameController;
  conversationListVersion?: number;
  workspaceGeneration?: number;
  outboxes?: Map<string, ConversationOutbox>;
  voice?: TerminalVoice & { openIntegrations?: () => void };
}) {
  const localOutboxes = useRef(new Map<string, ConversationOutbox>());
  const title = sandbox.display_title;
  const task = sandbox.task_description?.trim();
  const customTitle = Boolean(sandbox.title?.trim());
  const archive = historyId !== undefined;
  const deleted = sandbox.status === "deleted";
  const readOnly = archive || deleted;
  const renamer = !readOnly && canRenameAPISession(sandbox) ? rename : undefined;
  const [titleElement, setTitleElement] = useState<HTMLSpanElement | null>(null);
  const [titleClipped, setTitleClipped] = useState(false);
  const [cancel, setCancel] = useState<"pending" | "failed" | "ready">();
  const availability = sendAvailability(sandbox);
  const failed = !readOnly && availability.failed;
  const automaticCleanup = sandbox.status === "failed" && !sandbox.deletion_requested_at;
  const preparing = !readOnly && !failed && cancel !== "ready" && isUnfinishedCreation(sandbox);
  const canceling = cancel === "pending";
  const cancelFailed = preparing && cancel === "failed";
  const progress = preparing && <>
    <small className="header-repository" role="status">{canceling ? "Canceling…" : creationStage(undefined, sandbox)}</small>
    {onCancelCreation && <Button className="cancel-preparation" appearance="compact" variant="link" disabled={canceling} onClick={async () => {
      setCancel("pending");
      try { if (await onCancelCreation() === "ready") setCancel("ready"); }
      catch { setCancel("failed"); }
    }}>Cancel</Button>}
  </>;
  const { filesAvailable } = availability;
  const view = useSessionConversation(sandbox.id, historyId, conversationListVersion, workspaceGeneration);
  const resolution = view?.resolution;
  const conversationID = archive ? (resolution?.archiveAvailable ? historyId : undefined) : resolution?.current?.id;
  useFeedOpenAttempt(sandbox.id, !readOnly, conversationID, Boolean(resolution) && !conversationID, initial);
  const { view: ownerView } = useOwnerView();
  const unread = conversationID === resolution?.current?.id && Boolean(sandbox.unread);
  const firstUnread = unread && !ownerView.hidden_feed_sources.includes("primary") ? sandbox.first_unread_seq : undefined;
  const history = useConversationHistory(conversationID, !readOnly, firstUnread);
  // Each conversation's draft and pending sends live here, above the feed and the composer,
  // so a remount or a conversation switch keeps them.
  const outbox = conversationID && !archive ? outboxFor(outboxes ?? localOutboxes.current, conversationID, sandbox.id) : undefined;
  useLayoutEffect(() => {
    if (outbox) outbox.availability = sendAvailability(sandbox);
  }, [outbox, sandbox]);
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
  const failure = !readOnly && (failed ? creationStage(undefined, sandbox) : sandbox.failure);
  // Edit can restore a refused message after the chat stopped accepting sends.
  const hasFailedDraft = useSyncExternalStore(failed && outbox ? outbox.subscribe : () => () => {}, () => {
    const draft = failed && outbox?.getSnapshot();
    return Boolean(draft && (draft.draft || draft.draftAttachments.length));
  });
  const showComposer = !readOnly && !view?.problem && (!sandbox.deletion_phase || automaticCleanup) && snapshot && !snapshot.service_controlled &&
    (failed ? hasFailedDraft : snapshot.status === "active" || snapshot.status === "provisioning") && Boolean(primary);
  const dropTarget = showComposer && !failed ? outbox : undefined;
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
    {!readOnly && !automaticCleanup && <DeletionStatus sandbox={sandbox} />}
    <SessionHeader description={recap} repository={sandbox.repository_path || ''}
      headless={{ integration, progress, agents: archive ? undefined
        : <ConversationAgents participants={snapshot?.participants} selection={sandbox.agent_selection} catalog={catalog} />,
        state: archive ? "Read-only history"
          : failed || snapshot?.status === "failed" ? "Failed" : snapshot?.status === "stopped" ? "Stopped" : undefined }}
      title={<SessionTitleMenu id={sandbox.id} title={title} titleRef={setTitleElement} rename={renamer}
        recap={editableRecap ? recapSetting : undefined} messenger={messenger} filters={filter} filtersActive={filter ? filters.hidden.size > 0 : undefined}
        about={aboutSandbox(sandbox, workspace, snapshot?.participants.map(participant => ({ role: participant.role, ...currentSelection(participant) })), snapshot)}
        deleteAction={readOnly ? undefined : close => <DeleteSandboxMenuItem sandbox={sandbox}
          onDelete={() => { close(); onDelete(); }} />} />} metadata={<SandboxBadge sandbox={sandbox} className="header-sandbox-badge" />} actions={archive && !deleted
      ? <Button appearance="compact" variant="secondary" onClick={onReturnToConversation}>Back to conversation</Button>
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
      <SendAvailability.Provider value={{ ...availability, blocked: availability.blocked || canceling }}>
        <Suspense fallback={<p>Loading conversation…</p>}>
          <ConversationFeed sandbox={sandbox.id} active={filesAvailable} conversationID={conversationID} problem={view?.problem}
            emptyMessage={emptyMessage} state={history} outbox={outbox} composerOverlay={composerOverlay}
            participants={snapshot?.participants} hidden={filters.hidden}
            unread={unread} firstUnread={firstUnread} />
        </Suspense>
        {(showComposer || failure || cancelFailed) && <div className="headless-composer-overlay" ref={setComposerOverlay}>
          {cancelFailed && <ErrorText text="Cancellation could not be confirmed." />}
          {failure && <ErrorText text={failure} />}
          {showComposer && outbox && conversationID && <ConversationComposer key={conversationID} id={conversationID}
            outbox={outbox} ready={Boolean(history.history)} voice={voice} />}
        </div>}
      </SendAvailability.Provider>
      {dropTarget && dragTarget && <DropOverlay label="Drop files to attach" icon={<PaperclipIcon aria-hidden="true" />} />}
    </div>
  </div>;
}
