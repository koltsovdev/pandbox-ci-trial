import { lazySection, SectionRecovery } from "./lazySection";
import { Button } from "./ui/Button";
import { Dialog } from "./ui/Dialog";
import { Disclosure, DisclosureIndicator } from "./ui/Disclosure";
import { SettingsGroup } from "./ui/SettingsGroup";
import { SettingsRow } from "./ui/SettingsRow";
import { Switch } from "./ui/Switch";
import { AGENTS, AGENT_KINDS, isAgentKind, isAgentTab, canLaunchAgent } from "./agents";
import { DeleteSandboxButton, DeleteSandboxMenuItem } from "./DeleteSandboxButton";
import { aboutSandbox, AboutSandboxActions } from "./features/about-sandbox/AboutSandbox";
import { useTabClose, useCloseQuestion } from "./useTabClose";
import { TabCloseDialog } from "./TabCloseDialog";
import { DeletionEntries, DeletionRepository } from "./features/sandbox/DeletionEntries";
import { deletionQuestion, sandboxDeletionNotice } from "./features/sandbox/deletionNotice";
import { APIConnectionsPanel } from "./features/api-connections/APIConnectionsPanel";
import { ProfilesPanel } from "./features/profiles/ProfilesPanel";
import { useSandboxDeletion } from "./features/sandbox/useSandboxDeletion";
import { isAutomaticCleanup, isDeleting, useDeletionOutcomes } from "./features/sandbox/useDeletionOutcomes";
import type { SandboxDeleteResult } from "./features/sandbox/sandboxDeletion";
import { IntegrationsPanel } from "./features/integrations/IntegrationsPanel";
import { APIAccessPanel } from "./features/integrations/APIAccessPanel";
import { ErrorText } from "./StatusText";
import { useAccess, useProtectedRead } from "./features/auth/useProtectedRead";
import { accessSnapshot, currentAuthGeneration } from "./features/auth/authContext";
import {
  resourceError,
  isAuthInterruption,
} from "./features/auth/authOutcome";
import { DeletionStatus } from "./DeletionStatus";
import {
  connectionConfirmation,
  connectionDiagnosticContext,
  diagnoseConnection,
} from "./connectionDiagnostics";
import { ExecutionOutputStorage } from "./ExecutionOutputStorage";
import { ConversationHistoryStorage } from "./ConversationHistoryStorage";
import { canRenameAPISession, initialTabTitle } from "./sessionTitle";
import { HeadlessSandboxView } from "./HeadlessSandboxView";
import type { RuntimeSource } from "./headlessPresentation";
import { isUnfinishedCreation, mergeSessionProjection, mergeSessionMetadata } from "./sessionProjection";
import {
  type CSSProperties,
  FormEvent,
  type KeyboardEvent,
  Suspense,
  useCallback,
  useEffect,
  useLayoutEffect,
  useMemo,
  useRef,
  useState,
} from "react";
import { flushSync } from "react-dom";
import {
  api,
  APIError,
  CloseCheck,
  CodexLogin,
  IntegrationStatus,
  Owner,
  PIDSample,
  Repository,
  Session,
  TerminalLaunch,
  TerminalResource,
  ToolCatalog,
} from "./api";
import {
  observeIntegrations,
  useCodexConnection,
  type CodexConnectionAction,
} from "./features/auth/codexConnection";
import { newIdentity } from "./identity";
import { useWorkspaceNavigation } from "./useWorkspaceNavigation";
import { isPageRoute, type SettingsSection, type WorkspaceRoute } from "./workspaceNavigation";
import { canViewWorkspaceTab, firstSandboxRoute, firstWorkspaceRoute, isWorkspaceTab } from "./workspaceRouteResources";
import { MantineProvider } from "@mantine/core";
import {
  NewSandboxDialog,
  type SandboxSubmission,
  type SandboxLaunchSelection,
} from "./features/new-sandbox/NewSandboxDialog";
import { CreationWorkspace } from "./features/new-sandbox/CreationWorkspace";
import { anySourceConnected } from "./features/new-sandbox/RepositorySource";
import { LaunchPicker } from "./features/new-sandbox/LaunchPicker";
import {
  loadPending,
  saveAccepted,
  saveDraft,
  savePending,
  type LaunchMode,
  type PendingCreation,
} from "./features/new-sandbox/preferences";
import { AuthGate, useAuthControls } from "./features/auth/AuthGate";
import { OwnerTimeZoneProvider } from "./features/account/OwnerTimeZoneProvider";
import { OwnerAvatar } from "./features/account/OwnerAvatar";
import { OwnerAvatarProvider } from "./features/account/OwnerAvatarProvider";
import { useSessionGroups } from "./features/sessionGroups";
import { SessionGroupsProvider } from "./features/sessionGroups/SessionGroupsProvider";
import { OwnerViewProvider, useOwnerView } from "./features/account/OwnerViewProvider";
import { accountColorSchemeManager, OwnerThemeProvider, useOwnerTheme } from "./features/account/OwnerThemeProvider";
import { AppearanceSettings, ThemeStatus } from "./features/account/ThemeControls";
import { TimeZoneSettings } from "./features/account/TimeZoneSettings";
import { RecapDefaultsSettings } from "./features/account/RecapDefaultsSettings";
import { ReleaseUpdateNotice, ReleaseUpdateSettings } from "./features/account/ReleaseUpdateControls";
import { ReleaseUpdatesProvider } from "./features/account/ReleaseUpdatesProvider";
import { GitIdentitySettings } from "./features/account/GitIdentitySettings";
import { useTitleRename, type RenameController } from "./ui/InlineTitleEditor";
import { SessionTitleMenu } from "./ui/SessionTitleMenu";
import { DateTime } from "./ui/DateTime";
import { QuestionsPage } from "./features/questions/QuestionsPage";
import { keyOf, QuestionsContext } from "./features/questions/questionsContext";
import { questionsAvailable, useQuestionList } from "./features/questions/useQuestionList";
import { IconAlertCircleFilled } from "@tabler/icons-react";
import { automaticNetworkDelay, WorkspaceCoordinator, type WorkspaceConnectionState, type WorkspaceProjection } from "./workspaceStream";
import {
  MobileMenuButton,
  TerminalHeader,
  WorkspaceSidebar,
  clampSidebarWidth,
  useTerminalRename,
} from "./WorkspaceChrome";

import { WorkspaceConnectionStatus, useWorkspaceConnectionBadge } from "./WorkspaceConnectionBadge";
import { VoiceDock } from "./features/voice/VoicePanel";
import { VoiceController, browserVoiceDependencies } from "./features/voice/voiceController";
import { acceptCreation, advanceAcceptedCreation, observedCreation, refusedSandboxLimit, requestCreation, resolveCreationRepository, terminalPreset } from "./features/new-sandbox/creation";
import { sendAvailability, type ConversationOutbox } from "./features/conversationHistory/outbox";
import { workspaceReady } from "./browserPerformance";
import { interruptFeedOpen, opensFeed, startFeedOpen, startInitialFeed } from "./features/conversationHistory/feedOpenTiming";
import { openFromResources, openFromSidebar } from "./sandboxOpening";
import { openedAgain } from "./features/unread/unread";
import type { TerminalVoice } from "./Terminal";
import { SandboxServices } from "./features/sandbox/SandboxServices";

const Terminal = lazySection("Terminal", async () => (await import("./Terminal")).Terminal);
const ResourcesTab = lazySection("ResourcesTab", async () => (await import("./features/statistics/ResourcesTab")).ResourcesTab);
const ProcessChart = lazySection("ProcessChart", async () => (await import("./ProcessChart")).ProcessChart);
const settingsTabs = [
  { id: "account", label: "Account" },
  { id: "profiles", label: "Profiles" },
  { id: "integrations", label: "Integrations" },
  { id: "statistics", label: "Resources" },
] as const satisfies ReadonlyArray<{ id: SettingsSection; label: string }>;
type SettingsTab = SettingsSection;
const accountMFAWarning = "Two-factor authentication is not enabled";
type Preset = LaunchMode;
type TerminalUpdateSource = "runtime" | "workspace" | "mutation";
type CodexRestartOperation = {
  previousID: string;
  phase:
    | "canceling_previous"
    | "starting_replacement"
    | "resolving_replacement"
    | "cleanup_required"
    | "retry_ready";
  resolveUntil?: number;
};
const terminalLifecycleOrder: Record<TerminalResource["state"], number> = {
  starting: 0,
  running: 1,
  stopping: 2,
  ended: 3,
};

const isActiveCodexLogin = (login: CodexLogin | null | undefined) =>
  Boolean(
    login &&
      ["starting", "waiting", "canceling", "cleanup_pending"].includes(
        login.status,
      ),
  );

const terminalOpenRejectedBeforeAcceptance = (reason: unknown) => {
  if (!(reason instanceof APIError)) return false;
  const operationOutcome = (
    reason.body?.error as { operation_outcome?: unknown } | undefined
  )?.operation_outcome;
  // An HTTP error code describes this attempt, not the durable operation.
  // Only an explicit proof permits discarding its frozen key and payload.
  return operationOutcome === "rejected_before_acceptance";
};

export function mergeTerminalResource(
  existing: TerminalResource | undefined,
  incoming: TerminalResource,
  source: TerminalUpdateSource,
): TerminalResource {
  if (
    !existing ||
    existing.id !== incoming.id ||
    existing.generation !== incoming.generation ||
    existing.runtime_incarnation !== incoming.runtime_incarnation
  )
    return incoming;
  const incomingRevision = incoming.agent?.revision ?? -1;
  const existingRevision = existing.agent?.revision ?? -1;
  const incomingObserved = Date.parse(incoming.agent?.observed_at ?? "") || 0;
  const existingObserved = Date.parse(existing.agent?.observed_at ?? "") || 0;
  const agent =
    (source === "workspace" && incoming.observation_managed) ||
    (!existing.observation_managed &&
      (incomingRevision > existingRevision ||
        (incomingRevision === existingRevision &&
          incomingObserved >= existingObserved)))
      ? incoming.agent
      : existing.agent;
  const merged = { ...existing, ...incoming, agent };
  // Values and conversation-change clears share a durable API revision.
  // Delayed title mutations still merge their title without restoring old recap.
  if (
    source === "runtime" ||
    (incoming.recap_revision ?? 0) < (existing.recap_revision ?? 0)
  ) {
    merged.recap = existing.recap;
    merged.recap_revision = existing.recap_revision;
    merged.recap_enabled = existing.recap_enabled;
    merged.recap_setting_revision = existing.recap_setting_revision;
  } else {
    merged.recap = incoming.recap;
    merged.recap_revision = incoming.recap_revision;
    merged.recap_enabled = incoming.recap_enabled;
    merged.recap_setting_revision = incoming.recap_setting_revision;
  }
  // Inventory, mutation, and runtime responses can arrive out of order. A
  // terminal identity is never reused, so its lifecycle may only advance.
  if (
    terminalLifecycleOrder[incoming.state] <
    terminalLifecycleOrder[existing.state]
  ) {
    merged.state = existing.state;
    merged.display_state = existing.display_state;
    merged.display_reason = existing.display_reason;
    merged.end_reason = existing.end_reason;
    merged.start_failure_stage = existing.start_failure_stage;
    merged.exit_code = existing.exit_code;
    merged.close_operation_id = existing.close_operation_id;
    merged.closed_at = existing.closed_at;
  }
  // Runtime snapshots carry lifecycle and display state, but their title can
  // predate an acknowledged rename stored by the API.
  if (source === "runtime") {
    merged.title = existing.title;
    merged.title_revision = existing.title_revision;
    merged.title_updated_at = existing.title_updated_at;
  } else {
    const incomingTitleRevision = incoming.title_revision ?? 0;
    const existingTitleRevision = existing.title_revision ?? 0;
    if (incomingTitleRevision < existingTitleRevision) {
      merged.title = existing.title;
      merged.title_revision = existing.title_revision;
      merged.title_updated_at = existing.title_updated_at;
    }
  }
  return merged;
}

export function App() {
  return (
    <MantineProvider defaultColorScheme="dark" colorSchemeManager={accountColorSchemeManager}>
      <AuthGate>
        {(owner, controls) => (
          <OwnerThemeProvider key={owner.id}>
            <SessionGroupsProvider>
              <OwnerViewProvider ownerID={owner.id}>
                <OwnerTimeZoneProvider>
                  <OwnerAvatarProvider>
                    <ReleaseUpdatesProvider>
                      <Workspace
                        owner={owner}
                        onLogout={controls.logout}
                        onSecureAccount={controls.secureAccount}
                        onDisableMFA={controls.disableMFA}
                      />
                    </ReleaseUpdatesProvider>
                  </OwnerAvatarProvider>
                </OwnerTimeZoneProvider>
              </OwnerViewProvider>
            </SessionGroupsProvider>
          </OwnerThemeProvider>
        )}
      </AuthGate>
    </MantineProvider>
  );
}

type WorkspaceProps = {
  owner: Owner;
  onLogout: () => void;
  onSecureAccount: () => void;
  onDisableMFA: () => void;
};

function Workspace(props: WorkspaceProps) {
  const { loaded } = useOwnerTheme();
  const [sidebarWidth, setSidebarWidth] = useState(() => loadSidebarWidth(props.owner.id));
  // The same shell survives a browser recheck, even when the first theme read
  // must wait for verification. The workspace starts after the palette is set.
  return (
    <>
      <div className="app-shell" hidden={!loaded}
        style={{ "--sidebar-width": `${sidebarWidth}px`, display: loaded ? undefined : "none" } as CSSProperties}>
        {loaded && <WorkspaceContent {...props} sidebarWidth={sidebarWidth} onSidebarWidth={setSidebarWidth} />}
      </div>
      {!loaded && <p className="theme-loading" role="status">Loading workspace…</p>}
    </>
  );
}

function WorkspaceContent({
  owner,
  onLogout,
  onSecureAccount,
  onDisableMFA,
  sidebarWidth,
  onSidebarWidth,
}: WorkspaceProps & {
  sidebarWidth: number;
  onSidebarWidth: (width: number) => void;
}) {
  const [sandboxes, setSandboxes] = useState<Session[]>([]);
  const { refresh: refreshOwnerView } = useOwnerView();
  const { refresh: refreshSessionGroups } = useSessionGroups();
  const latestWorkspace = useRef<WorkspaceProjection | undefined>(undefined);
  const questionState = useQuestionList(sandboxes, latestWorkspace.current);
  const showQuestion = useRef<(number: number) => void>(() => {});
  const questions = useMemo(() => ({ ...questionState, show: (number: number) => showQuestion.current(number) }), [questionState]);
  const sandboxTombstones = useRef(new Set<string>());
  const sandboxRemovedAt = useRef(new Map<string, number>());
  const addressSession = useRef<string | undefined>(undefined);
  const [runtimeSource, setRuntimeSource] = useState<RuntimeSource>({
    connected: false,
  });
  const [tabs, setTabs] = useState<Record<string, TerminalResource[]>>({});
  const tabsRef = useRef<Record<string, TerminalResource[]>>({});
  tabsRef.current = tabs;
  const pagedTabIDs = useRef<Record<string, Set<string>>>({});
  const terminalCacheRevision = useRef(0);
  const terminalRemovedAt = useRef(new Map<string, number>());
  // REST history is an extension of an authoritative Workspace snapshot.
  // These refs fence every asynchronous publisher which can extend it.
  const terminalClosedIDs = useRef(new Set<string>());
  const terminalValidationTokens = useRef(new Map<string, number>());
  const terminalValidationControllers = useRef(
    new Map<string, AbortController>(),
  );
  const workspaceSnapshotGeneration = useRef(0);
  const tabPageRequestTokens = useRef(new Map<string, number>());
  const tabPageControllers = useRef(new Map<string, AbortController>());
  const confirmTerminalClosed = useCallback(
    (terminalID: string, sessionID: string) => {
      terminalClosedIDs.current.add(terminalID);
      pagedTabIDs.current[sessionID]?.delete(terminalID);
      const token = ++terminalCacheRevision.current;
      terminalRemovedAt.current.set(terminalID, token);
      terminalValidationTokens.current.set(terminalID, token);
      terminalValidationControllers.current.get(terminalID)?.abort();
    },
    [],
  );
  const [terminalLimits, setTerminalLimits] = useState<Record<string, number>>(
    {},
  );
  const [pidSamples, setPIDSamples] = useState<Record<string, PIDSample>>({});
  const [metricsFreshUntil, setMetricsFreshUntil] = useState<number>();
  const [pidHistoryRevision, setPIDHistoryRevision] = useState(0);
  const workspaceConnectionState = useRef("connecting");
  const [connectionState, setConnectionState] = useState<WorkspaceConnectionState>("connecting");
  const connectionBadge = useWorkspaceConnectionBadge(connectionState);
  const workspaceAuthoritative = connectionState === "live";
  const [tabCursors, setTabCursors] = useState<Record<string, string>>({});
  const loadingTabPages = useRef(new Set<string>());
  const [tabPageLoads, setTabPageLoads] = useState<Record<string, boolean>>({});
  const [tabPageErrors, setTabPageErrors] = useState<Record<string, string>>(
    {},
  );
  const [agentNow, setAgentNow] = useState(() => Date.now());
  const [pendingCloses, setPendingCloses] = useState<Record<string, string>>(
    {},
  );
  const [knownRepositories, setKnownRepositories] = useState<Repository[]>([]);
  const knownRepositoriesRef = useRef<Repository[]>([]);
  const repositoryLookupGeneration = useRef(0);
  const repositoryLookups = useRef<{
    controller: AbortController;
    timers: Set<number>;
  } | null>(null);
  knownRepositoriesRef.current = knownRepositories;
  const [integrations, setIntegrations] = useState<IntegrationStatus>({
    gitlab: false,
    github: false,
    codex_connection: { state: "not_connected", can_launch: false },
  });
  // Voice state is shared by the workspace views.
  const voiceLimit = useRef(integrations.voice_max_seconds);
  voiceLimit.current = integrations.voice_max_seconds;
  const [voice] = useState(
    () =>
      new VoiceController(
        browserVoiceDependencies(owner.id, api.transcribe, () => voiceLimit.current),
      ),
  );
  const conversationOutboxes = useRef(new Map<string, ConversationOutbox>());
  // Uploads and queued sends can outlive the open chat.
  useLayoutEffect(() => {
    for (const outbox of conversationOutboxes.current.values()) {
      if (!outbox.getSnapshot().sends.length) continue;
      const session = sandboxes.find(item => item.id === outbox.sandbox);
      if (session) outbox.availability = sendAvailability(session);
    }
  }, [sandboxes]);
  useEffect(() => () => voice.dispose(), [voice]);
  // Sign-in or identity verification hides the workspace: voice stops too.
  const accessSuspended = useAccess().phase !== "ready";
  useLayoutEffect(() => {
    if (workspaceAuthoritative && !accessSuspended) workspaceReady();
  }, [workspaceAuthoritative, accessSuspended]);
  useEffect(() => {
    if (accessSuspended) voice.suspend();
    else void voice.restore();
  }, [accessSuspended, voice]);
  // A feed opening that waits for an access check is not measured.
  useEffect(() => {
    if (accessSuspended) interruptFeedOpen();
  }, [accessSuspended]);
  // Voice belongs to live agent terminals only, wherever they are shown.
  const voiceFor = (tab?: TerminalResource): TerminalVoice | undefined =>
    tab && isAgentTab(tab)
      ? { controller: voice, openai: Boolean(integrations.openai) }
      : undefined;
  const workspaceLogin = useRef<CodexLogin | null>(null);
  const workspaceLive = useRef(false);
  const [codexLogin, setCodexLogin] = useState<CodexLogin | null>(null);
  const [codexLoginOpen, setCodexLoginOpen] = useState(false);
  const codexLoginReturn = useRef<
    ({ kind: "settings" } | { kind: "new-sandbox" } | { kind: "open-tab"; sandbox: Session }) & { revision: number } | null
  >(null);
  const codexFlowGeneration = useRef(0);
  const codexFlowRequest = useRef<AbortController | null>(null);
  const codexCancelRequests = useRef(new Set<string>());
  const codexRestartOperation = useRef<CodexRestartOperation | null>(null);
  const integrationsFromWorkspace = useRef(false);
  const [tools, setTools] = useState<ToolCatalog[]>([]);
  const [newSandbox, setNewSandboxOpen] = useState(false);
  // The profile New sandbox opens with when About sandbox asks for one.
  const [newSandboxProfile, setNewSandboxProfile] = useState<string>();
  const newSandboxRevision = useRef(0);
  const setNewSandbox = useCallback((opened: boolean, profile?: string) => {
    newSandboxRevision.current++;
    setNewSandboxProfile(opened ? profile : undefined);
    setNewSandboxOpen(opened);
  }, []);
  const [retryLaunch, setRetryLaunch] = useState<SandboxLaunchSelection>();
  const openNewSandbox = () => {
    setRetryLaunch(undefined);
    setNewSandbox(true);
  };
  const [openIn, setOpenTarget] = useState<Session | null>(null);
  const openTabAction = useRef(0);
  const setOpenIn = useCallback((target: Session | null) => {
    openTabAction.current++;
    setOpenTarget(target);
  }, []);
  const [workspaceCoordinator, setWorkspaceCoordinator] = useState<WorkspaceCoordinator>();
  const settingsDraftDirty = useRef(false);
  const onProfileDirty = useCallback((dirty: boolean) => { settingsDraftDirty.current = dirty; }, []);
  const confirmSettingsDraftDiscard = () =>
    !settingsDraftDirty.current || window.confirm("Discard your profile changes?");
  const navigation = useWorkspaceNavigation({
    confirmLeave: confirmSettingsDraftDiscard,
    accepted: (previous, next, mode) => {
      if (previous.kind === "settings" && previous.section === "profiles" &&
        (next.kind !== "settings" || next.section !== "profiles")) settingsDraftDirty.current = false;
      if (mode === "pop") {
        leaveCodexLoginForNavigation();
        setRetryLaunch(undefined);
        setNewSandbox(false);
        setOpenIn(null);
        setCloseReport(null);
        setRetainedDelete(null);
        setTabCloseQuestion(null);
        hideMobileNavigation("workspace");
      }
    },
  });
  const { route, revision: routeRevision, current: currentRoute, navigate, isCurrent: isCurrentRoute } = navigation;
  const routedSandbox = route.kind === "sandbox" || route.kind === "terminal" ? route.sandboxId : null;
  const routedTab = route.kind === "terminal" ? route.terminalId : null;
  const [sidebarGrouped, setSidebarGrouped] = useState(() =>
    loadSidebarGrouping(owner.id),
  );
  const [mobileNavigationOpen, setMobileNavigationOpen] = useState(false);
  const mobileMenuButtonRef = useRef<HTMLButtonElement>(null);
  const workspaceRef = useRef<HTMLElement>(null);
  const restoreAfterNewSandboxClose = useRef(false);
  const [closeReport, setCloseReport] = useState<{
    id: string;
    report?: CloseCheck;
    unavailableRequest?: string;
  } | null>(null);
  const [error, setError] = useState("");
  // Closing the last tab can delete its sandbox.
  const tabDeletion = useRef<(id: string) => void>(() => {});
  const closeQuestion = useCloseQuestion(
    useCallback(() => setError("The sandbox changed. Check its status and use Delete sandbox if you still want to remove it."), []),
    useCallback((reason: unknown) => setError(resourceError(reason)), []),
    useCallback((id: string) => tabDeletion.current(id), []),
  );
  const { question: tabCloseQuestion, showQuestion: setTabCloseQuestion } = closeQuestion;
  const [creation, setCreation] = useState<PendingCreation | null>(() =>
    loadPending(owner.id),
  );
  const [displayedInitialTab, setDisplayedInitialTab] = useState<{ key: string; sandboxId: string; terminalId: string } | undefined>(() =>
    creation?.state === "ready" && creation.sessionId && creation.displayedTerminalId && !creation.cancelRequested
      ? { key: creation.key, sandboxId: creation.sessionId, terminalId: creation.displayedTerminalId }
      : undefined,
  );
  const creationRef = useRef(creation);
  creationRef.current = creation;
  const [localCreation, setLocalCreation] = useState(() =>
    route.kind === "workspace" && creation
      ? { key: creation.key, revision: routeRevision, dialogRevision: newSandboxRevision.current } : null,
  );
  const localCreationRef = useRef(localCreation);
  const activeCreation = localCreation?.revision === routeRevision && localCreation.key === creation?.key;
  const selectedSandbox = activeCreation && creation ? `pending:${creation.key}` : routedSandbox;
  const selectedTab = activeCreation ? null : routedTab;
  const settings = route.kind === "settings" && !activeCreation ? route.section : null;
  const questionsSelected = route.kind === "questions" && !activeCreation;
  const selectPendingCreation = (pending: PendingCreation) => {
    const view = { key: pending.key, revision: currentRoute.current.revision, dialogRevision: newSandboxRevision.current };
    localCreationRef.current = view;
    setLocalCreation(view);
  };
  const ownsPendingCreation = (key: string) => {
    const view = localCreationRef.current;
    return view?.key === key && isCurrentRoute(view.revision) && accessSnapshot().phase === "ready";
  };
  const clearPendingCreationView = (key?: string) => {
    if (key !== undefined && localCreationRef.current?.key !== key) return;
    localCreationRef.current = null;
    setLocalCreation(null);
  };
  const advanceCreation = (key: string, sandboxId: string) => {
    if (!ownsPendingCreation(key)) return false;
    const mode = currentRoute.current.route.kind === "workspace" ? "replace" : "push";
    if (!navigate({ kind: "sandbox", sandboxId }, mode)) return false;
    clearPendingCreationView(key);
    return true;
  };
  const selectSettings = (section: SettingsTab) => {
    if (!navigate({ kind: "settings", section })) return false;
    clearPendingCreationView();
    leaveCodexLoginForNavigation();
    return true;
  };
  const selectQuestions = (question?: number) => {
    if (!navigate({ kind: "questions", question })) return false;
    clearPendingCreationView();
    leaveCodexLoginForNavigation();
    return true;
  };
  showQuestion.current = selectQuestions;
  const publishCreation = useCallback(
    (value: PendingCreation) => {
      creationRef.current = value;
      savePending(owner.id, value);
      setCreation(value);
    },
    [owner.id],
  );
  const cancellationRequests = useRef(new Set<string>());
  const [cancelAttempt, setCancelAttempt] = useState(0);
  const hideMobileNavigation = useCallback(
    (focus: "menu" | "workspace" | "none" = "menu") => {
      if (!mobileNavigationOpen) return;
      setMobileNavigationOpen(false);
      if (focus !== "none")
        queueMicrotask(() => {
          if (focus === "menu") mobileMenuButtonRef.current?.focus();
          else workspaceRef.current?.focus();
        });
    },
    [mobileNavigationOpen],
  );
  useEffect(() => {
    const onKeyDown = (event: globalThis.KeyboardEvent) => {
      if (event.key !== "Escape" || !mobileNavigationOpen) return;
      event.preventDefault();
      hideMobileNavigation();
    };
    const onResize = () => {
      if (window.innerWidth > 760) setMobileNavigationOpen(false);
    };
    window.addEventListener("keydown", onKeyDown);
    window.addEventListener("resize", onResize);
    document.body.classList.toggle(
      "mobile-navigation-visible",
      mobileNavigationOpen,
    );
    return () => {
      window.removeEventListener("keydown", onKeyDown);
      window.removeEventListener("resize", onResize);
      document.body.classList.remove("mobile-navigation-visible");
    };
  }, [hideMobileNavigation, mobileNavigationOpen]);
  const focusMobileMenu = useCallback(() => {
    if (window.innerWidth <= 760) mobileMenuButtonRef.current?.focus();
  }, []);
  const closeModalWithMobileFocus = useCallback(
    (close: () => void) => {
      flushSync(close);
      window.requestAnimationFrame(focusMobileMenu);
    },
    [focusMobileMenu],
  );
  const finishNewSandboxClose = useCallback(() => {
    if (!restoreAfterNewSandboxClose.current) return;
    restoreAfterNewSandboxClose.current = false;
    focusMobileMenu();
  }, [focusMobileMenu]);
  useEffect(() => {
    type ValidationTask = {
      terminal: TerminalResource;
      token: number;
    };
    let stopped = false;
    let activeValidations = 0;
    let lastSnapshotGeneration = 0;
    const validationQueue: ValidationTask[] = [];
    const validationTokens = terminalValidationTokens.current;
    const validationControllers = terminalValidationControllers.current;
    const removeConfirmed = (terminal: TerminalResource, token: number) => {
      if (validationTokens.get(terminal.id) !== token) return;
      confirmTerminalClosed(terminal.id, terminal.session_id);
      setTabs((current) => ({
        ...current,
        [terminal.session_id]: (current[terminal.session_id] ?? []).filter(
          (item) => item.id !== terminal.id,
        ),
      }));
    };
    const waitForRetry = (milliseconds: number, signal: AbortSignal) =>
      new Promise<void>((resolve, reject) => {
        const onAbort = () => {
          window.clearTimeout(timer);
          reject(new DOMException("Canceled", "AbortError"));
        };
        const timer = window.setTimeout(() => {
          signal.removeEventListener("abort", onAbort);
          resolve();
        }, milliseconds);
        signal.addEventListener("abort", onAbort, { once: true });
      });
    const runValidation = async ({ terminal, token }: ValidationTask) => {
      const controller = new AbortController();
      validationControllers.get(terminal.id)?.abort();
      validationControllers.set(terminal.id, controller);
      try {
        for (let attempt = 0; attempt < 3; attempt++) {
          if (stopped || validationTokens.get(terminal.id) !== token) return;
          const requestController = new AbortController();
          const cancelRequest = () => requestController.abort();
          controller.signal.addEventListener("abort", cancelRequest, {
            once: true,
          });
          const timeout = window.setTimeout(
            () => requestController.abort(),
            5_000,
          );
          try {
            const result = (
              await api.terminal(terminal.id, requestController.signal)
            ).terminal;
            if (
              validationTokens.get(terminal.id) !== token ||
              terminalClosedIDs.current.has(terminal.id)
            )
              return;
            if (result.closed_at) {
              removeConfirmed(terminal, token);
              return;
            }
            const paged =
              pagedTabIDs.current[result.session_id] ?? new Set<string>();
            paged.add(result.id);
            pagedTabIDs.current[result.session_id] = paged;
            setTabs((current) => {
              if (
                validationTokens.get(terminal.id) !== token ||
                terminalClosedIDs.current.has(result.id)
              )
                return current;
              const entries = current[result.session_id] ?? [];
              return {
                ...current,
                [result.session_id]: entries.some(
                  (item) => item.id === result.id,
                )
                  ? entries.map((item) =>
                      item.id === result.id
                        ? mergeTerminalResource(item, result, "workspace")
                        : item,
                    )
                  : [...entries, result],
              };
            });
            setTabPageErrors((current) => ({
              ...current,
              [result.session_id]: "",
            }));
            return;
          } catch (reason) {
            if (stopped || validationTokens.get(terminal.id) !== token) return;
            if (reason instanceof APIError && reason.status === 404) {
              removeConfirmed(terminal, token);
              return;
            }
            setTabPageErrors((current) => ({
              ...current,
              [terminal.session_id]:
                "Refreshing Tab history… The last confirmed entry is still shown.",
            }));
            if (attempt === 2) {
              setTabPageErrors((current) => ({
                ...current,
                [terminal.session_id]:
                  "Tab history could not be refreshed. The last confirmed entry is still shown.",
              }));
              return;
            }
            await waitForRetry(250 * 2 ** attempt, controller.signal);
          } finally {
            window.clearTimeout(timeout);
            controller.signal.removeEventListener("abort", cancelRequest);
          }
        }
      } catch (reason) {
        if (!(reason instanceof DOMException && reason.name === "AbortError"))
          setTabPageErrors((current) => ({
            ...current,
            [terminal.session_id]:
              "Tab history could not be refreshed. The last confirmed entry is still shown.",
          }));
      } finally {
        if (validationControllers.get(terminal.id) === controller)
          validationControllers.delete(terminal.id);
      }
    };
    const pumpValidations = () => {
      while (!stopped && activeValidations < 3 && validationQueue.length) {
        const task = validationQueue.shift()!;
        if (validationTokens.get(task.terminal.id) !== task.token) continue;
        activeValidations++;
        void runValidation(task).finally(() => {
          activeValidations--;
          pumpValidations();
        });
      }
    };
    const validatePagedTerminal = (terminal: TerminalResource) => {
      if (!pagedTabIDs.current[terminal.session_id]?.has(terminal.id)) return;
      const token = ++terminalCacheRevision.current;
      terminalRemovedAt.current.set(terminal.id, token);
      validationTokens.set(terminal.id, token);
      validationControllers.get(terminal.id)?.abort();
      validationQueue.push({ terminal, token });
      pumpValidations();
    };
    const coordinator = new WorkspaceCoordinator(owner.id, (projection) => {
      latestWorkspace.current = projection;
      const replacementSnapshot = projection.snapshotGeneration > lastSnapshotGeneration;
      // An exact read extends the inventory only until its next full snapshot.
      // An absent sandbox then needs another read before the route can change.
      if (replacementSnapshot) addressSession.current = undefined;
      const previousConnectionState = workspaceConnectionState.current;
      workspaceConnectionState.current = projection.state;
      setConnectionState(projection.state);
      connectionDiagnosticContext({ workspace_state: projection.state });
      if (
        projection.state === "live" &&
        previousConnectionState === "resynchronizing"
      )
        setPIDHistoryRevision((value) => value + 1);
      workspaceLive.current =
        projection.state === "live" && Boolean(projection.integrations);
      workspaceLogin.current = projection.integrations?.login ?? null;
      if (workspaceLogin.current)
        window.dispatchEvent(new Event("pandbox-codex-login-updated"));
      setRuntimeSource((previous) => ({
        connected: projection.state === "live",
        health: projection.sourceHealth.runtime,
        observedAt: projection.sourceObservedAt.runtime,
        freshUntil: projection.sourceFreshUntil?.runtime,
        // Freeze freshness so a long outage preserves the last runtime status.
        disconnectedAt: projection.state === "live" ? undefined :
          previous?.disconnectedAt ?? { wall: Date.now(), monotonic: performance.now() },
      }));
      for (const item of projection.sessions) {
        if (item.status === "deleted") {
          sandboxTombstones.current.add(item.id);
        }
        if (item.id === addressSession.current) addressSession.current = undefined;
      }
      for (const id of projection.removedSessionIDs ?? []) {
        sandboxRemovedAt.current.set(id, (sandboxRemovedAt.current.get(id) ?? 0) + 1);
        if (id === addressSession.current) addressSession.current = undefined;
      }
      const addressed = addressSession.current;
      setSandboxes((current) => {
        const known = new Map(current.map((item) => [item.id, item]));
        const next = projection.sessions.filter((item) => !sandboxTombstones.current.has(item.id)).map((item) =>
          mergeSessionProjection(known.get(item.id), item),
        );
        const fromAddress = addressed && known.get(addressed);
        if (fromAddress && !sandboxTombstones.current.has(fromAddress.id) && !next.some((item) => item.id === fromAddress.id)) next.push(fromAddress);
        return next;
      });
      setTerminalLimits(projection.terminalLimits);
      setPIDSamples(projection.pidSamples ?? {});
      setMetricsFreshUntil(projection.sourceFreshUntil?.metrics);
      for (const incoming of Object.values(projection.terminals))
        for (const terminal of incoming)
          if (terminal.closed_at)
            confirmTerminalClosed(terminal.id, terminal.session_id);
      for (const terminal of projection.closedTerminals ?? [])
        confirmTerminalClosed(terminal.id, terminal.session_id);
      if (projection.integrations) {
        integrationsFromWorkspace.current = true;
        setIntegrations((previous) =>
          observeIntegrations(previous, projection.integrations!),
        );
      }
      setTabCursors(projection.terminalCursors);
      for (const terminalID of projection.removedTerminalIDs ?? []) {
        terminalRemovedAt.current.set(terminalID, ++terminalCacheRevision.current);
        let previous: TerminalResource | undefined;
        for (const entries of Object.values(tabsRef.current)) {
          const found = entries.find((item) => item.id === terminalID);
          if (found) previous = found;
        }
        if (previous) validatePagedTerminal(previous);
      }
      if (replacementSnapshot) {
        lastSnapshotGeneration = projection.snapshotGeneration;
        workspaceSnapshotGeneration.current = projection.snapshotGeneration;
        // A replacement snapshot revokes every page request begun against an
        // older cursor. Its late result must not publish rows or next_cursor.
        for (const sessionID of loadingTabPages.current) {
          tabPageRequestTokens.current.set(
            sessionID,
            (tabPageRequestTokens.current.get(sessionID) ?? 0) + 1,
          );
          tabPageControllers.current.get(sessionID)?.abort();
          tabPageControllers.current.delete(sessionID);
          loadingTabPages.current.delete(sessionID);
          setTabPageLoads((current) => ({ ...current, [sessionID]: false }));
        }
        for (const [sessionID, ids] of Object.entries(pagedTabIDs.current)) {
          for (const terminalID of ids) {
            const terminal = tabsRef.current[sessionID]?.find(
              (item) => item.id === terminalID,
            );
            if (terminal) validatePagedTerminal(terminal);
          }
        }
      }
      setTabs((current) => {
        const next: Record<string, TerminalResource[]> = {};
        const projectedTabs = { ...projection.terminals };
        if (addressed && !(addressed in projectedTabs)) projectedTabs[addressed] = [];
        // A sandbox without streamed Tabs has no entry, but may own a kept row.
        for (const session of projection.sessions)
          if (pagedTabIDs.current[session.id]?.size) projectedTabs[session.id] ??= [];
        for (const [sessionID, incoming] of Object.entries(projectedTabs)) {
          if (sandboxTombstones.current.has(sessionID)) continue;
          const known = new Map(
            (current[sessionID] ?? []).map((item) => [item.id, item]),
          );
          const projected = incoming
            .map((item) =>
              mergeTerminalResource(
                known.get(item.id),
                { ...item, transport_stale: projection.state !== "live" },
                "workspace",
              ),
            )
            .filter(
              (item) =>
                !item.closed_at && !terminalClosedIDs.current.has(item.id),
            );
          const projectedIDs = new Set(projected.map((item) => item.id));
          // REST pagination extends the first Workspace page. Preserve only
          // rows known to come from an explicitly loaded page; a row omitted
          // from the authoritative first page must otherwise disappear.
          const paged = pagedTabIDs.current[sessionID] ?? new Set<string>();
          next[sessionID] = [
            ...projected,
            ...(current[sessionID] ?? []).filter(
              (item) =>
                paged.has(item.id) &&
                !item.closed_at &&
                !terminalClosedIDs.current.has(item.id) &&
                !projectedIDs.has(item.id),
            ).map((item) => ({ ...item, transport_stale: projection.state !== "live" })),
          ];
        }
        return next;
      });
    }, refreshOwnerView, refreshSessionGroups);
    setWorkspaceCoordinator(coordinator);
    coordinator.start();
    return () => {
      stopped = true;
      coordinator.stop();
      validationQueue.length = 0;
      for (const controller of validationControllers.values())
        controller.abort();
      validationControllers.clear();
      validationTokens.clear();
      for (const controller of tabPageControllers.current.values())
        controller.abort();
      tabPageControllers.current.clear();
    };
  }, [confirmTerminalClosed, owner.id, refreshOwnerView, refreshSessionGroups]);
  const retiredCreations = useRef(new Set<string>());
  const readyCreations = useRef(new Set<string>());
  const retireCreation = useCallback(
    (key: string) => {
      retiredCreations.current.add(key);
      readyCreations.current.delete(key);
      if (loadPending(owner.id)?.key === key) savePending(owner.id, null);
      if (creationRef.current?.key === key) creationRef.current = null;
      setCreation((current) => (current?.key === key ? null : current));
    },
    [owner.id],
  );
  const acceptedCreationInInventory = !activeCreation && workspaceAuthoritative && Boolean(creation?.sessionId &&
    sandboxes.some(sandbox => sandbox.id === creation.sessionId));
  useEffect(() => {
    if (accessSuspended || !creation || (!activeCreation && !acceptedCreationInInventory)) return;
    advanceAcceptedCreation(creation, advanceCreation, retireCreation, acceptedCreationInInventory);
  }, [creation?.key, creation?.sessionId, creation?.cancelRequested, activeCreation, accessSuspended, acceptedCreationInInventory]);
  useEffect(() => {
    if (!creation || creation.sessionId || creation.headless) return;
    const acceptedSession = sandboxes.find(
      (item) =>
        item.initial_terminal?.operation_id === creation.initialOperation ||
        item.provisioning?.initial_terminal_operation_id ===
          creation.initialOperation,
    );
    if (!acceptedSession) return;
    diagnoseConnection("creation_accepted", {
      endpoint_category: "sandbox_creation",
      operation_id: creation.initialOperation,
      sandbox_id: acceptedSession.id,
      outcome: "accepted",
      acceptance_source: "workspace",
    });
    const accepted: PendingCreation = {
      ...(creationRef.current?.key === creation.key
        ? creationRef.current
        : creation),
      state: "accepted",
      sessionId: acceptedSession.id,
    };
    saveAccepted(owner.id, creation.draft);
    creationRef.current = accepted;
    savePending(owner.id, accepted);
    setCreation((current) =>
      current?.key === creation.key && !current.sessionId ? accepted : current,
    );
    advanceCreation(creation.key, acceptedSession.id);
  }, [
    creation?.key,
    creation?.sessionId,
    creation?.initialOperation,
    sandboxes,
    owner.id,
  ]);
  const refreshSequence = useRef(0);
  const refresh = async (signal?: AbortSignal, check = false) => {
    const sequence = ++refreshSequence.current;
    try {
      const integrationResult = await api.integrations(signal);
      if (check)
        diagnoseConnection("connection_check", {
          ...connectionConfirmation(
            integrationResult.integrations.codex_connection,
          ),
          outcome: "completed",
        });
      const toolResult = await api.tools(signal);
      if (sequence !== refreshSequence.current || signal?.aborted) return;
      diagnoseConnection(
        integrationsFromWorkspace.current
          ? "integration_ignored"
          : "integration_applied",
        {
          ...connectionConfirmation(
            integrationResult.integrations.codex_connection,
          ),
          outcome: integrationsFromWorkspace.current ? "ignored" : "applied",
          blocked_reason: integrationsFromWorkspace.current
            ? "confirmation_ignored_workspace"
            : "none",
          endpoint_category: "integration_status",
        },
      );
      if (!integrationsFromWorkspace.current)
        setIntegrations((previous) =>
          observeIntegrations(previous, integrationResult.integrations),
        );
      setTools(toolResult.tools ?? []);
    } catch (reason) {
      if (
        sequence !== refreshSequence.current ||
        signal?.aborted ||
        isAuthInterruption(reason)
      )
        return;
      if (check) diagnoseConnection("connection_check", { outcome: "failed" });
      setError(message(reason));
    }
  };
  const enterCodexLogin = (
    source: "settings" | "new-sandbox" | { sandbox: Session },
  ) => {
    codexLoginReturn.current =
      typeof source === "string"
        ? { kind: source, revision: currentRoute.current.revision }
        : { kind: "open-tab", sandbox: source.sandbox, revision: currentRoute.current.revision };
    if (source === "new-sandbox") setNewSandbox(false);
    if (typeof source === "object") setOpenIn(null);
    setCodexLoginOpen(true);
  };
  const leaveCodexLogin = () => {
    const destination = codexLoginReturn.current;
    leaveCodexLoginForNavigation();
    if (!destination || !isCurrentRoute(destination.revision) || accessSnapshot().phase !== "ready") return;
    if (destination?.kind === "new-sandbox") setNewSandbox(true);
    if (destination?.kind === "open-tab") setOpenIn(destination.sandbox);
  };
  const leaveCodexLoginForNavigation = () => {
    if (!codexLoginReturn.current) return;
    codexFlowGeneration.current++;
    codexFlowRequest.current?.abort();
    codexRestartOperation.current = null;
    setCodexLoginOpen(false);
    codexLoginReturn.current = null;
  };
  const acceptResolvedCodexLogin = async (
    login: CodexLogin,
    generation: number,
    signal: AbortSignal,
  ) => {
    if (codexFlowGeneration.current !== generation) return false;
    setCodexLogin(login);
    if (login.status === "connected") {
      await refresh(signal);
      if (codexFlowGeneration.current === generation) leaveCodexLogin();
    }
    return true;
  };
  const adoptCurrentCodexLogin = async (
    controller: AbortController,
    generation: number,
    previousID = "",
    timeoutMs = 10_000,
  ) => {
    const recoverySignal = AbortSignal.any([
      controller.signal,
      AbortSignal.timeout(Math.max(1, timeoutMs)),
    ]);
    const current = await api.currentCodexLogin(recoverySignal);
    if (codexFlowGeneration.current !== generation) return true;
    if (current?.login && current.login.id !== previousID) {
      if (
        current.login.status === "failed" ||
        current.login.status === "canceled"
      ) {
        if (codexRestartOperation.current) {
          codexRestartOperation.current = {
            previousID: current.login.id,
            phase:
              current.login.status === "canceled"
                ? "retry_ready"
                : "cleanup_required",
          };
        }
        setCodexLogin({ ...current.login, restart_required: true });
        return true;
      }
      if (
        !isActiveCodexLogin(current.login) &&
        current.login.status !== "connected"
      )
        return false;
      return acceptResolvedCodexLogin(
        current.login,
        generation,
        recoverySignal,
      );
    }
    return false;
  };
  const startAndResolveCodexLogin = async (
    controller: AbortController,
    generation: number,
    previousID = "",
    deadline = Date.now() + 10_000,
  ) => {
    try {
      const startSignal = AbortSignal.any([
        controller.signal,
        AbortSignal.timeout(Math.max(1, deadline - Date.now())),
      ]);
      const result = await api.startCodexLogin(startSignal);
      if (codexFlowGeneration.current !== generation) return true;
      if (result.login.id !== previousID) {
        return acceptResolvedCodexLogin(result.login, generation, startSignal);
      }
      throw new Error("Codex sign-in replacement was not created");
    } catch (reason) {
      if (codexFlowGeneration.current !== generation) return true;
      try {
        if (
          await adoptCurrentCodexLogin(
            controller,
            generation,
            previousID,
            Math.max(1, deadline - Date.now()),
          )
        )
          return true;
      } catch {
        // Keep the original start failure when the authoritative read is also
        // unavailable. Restart recovery will keep resolving current state and
        // will never issue a second POST for this intent.
      }
      throw reason;
    }
  };
  const finishCodexRestart = (flowID: string, generation: number) => {
    if (
      codexFlowGeneration.current !== generation ||
      codexRestartOperation.current?.previousID !== flowID
    )
      return;
    if (codexRestartOperation.current.phase !== "retry_ready")
      codexRestartOperation.current = null;
    setError("");
  };
  const rejectCodexRestart = (
    flow: CodexLogin,
    reason: unknown,
    generation: number,
  ) => {
    if (codexFlowGeneration.current !== generation) return;
    codexRestartOperation.current = {
      previousID: flow.id,
      phase: "retry_ready",
    };
    const detail = message(reason);
    setCodexLogin({
      ...flow,
      status: "canceled",
      restart_required: true,
      error: detail,
    });
    setError(detail);
  };
  const beginCodexConnection = async (
    action: Exclude<CodexConnectionAction, null>,
    source: "settings" | "new-sandbox" | { sandbox: Session } = "settings",
    launch?: SandboxLaunchSelection,
  ) => {
    if (action === "check") {
      diagnoseConnection("connection_check", {
        ...connectionConfirmation(integrations.codex_connection),
        outcome: "clicked",
      });
      setError("");
      try {
        await api.checkCodexConnection(AbortSignal.timeout(10_000));
        await refresh(AbortSignal.timeout(10_000), true);
      } catch (reason) {
        setError(message(reason));
      }
      return;
    }
    // The login view replaces Settings, which would drop an unsaved profile draft.
    if (!confirmSettingsDraftDiscard()) return;
    if (source === "new-sandbox" && launch) setRetryLaunch(launch);
    enterCodexLogin(source);
    if (isActiveCodexLogin(codexLogin)) {
      return;
    }
    const generation = ++codexFlowGeneration.current;
    codexFlowRequest.current?.abort();
    const controller = new AbortController();
    codexFlowRequest.current = controller;
    const signal = AbortSignal.any([
      controller.signal,
      AbortSignal.timeout(10_000),
    ]);
    setError("");
    try {
      const current = await api.currentCodexLogin(signal);
      if (codexFlowGeneration.current !== generation) return;
      if (current?.login && isActiveCodexLogin(current.login)) {
        setCodexLogin(current.login);
        return;
      }
      setCodexLogin(null);
      if (action === "reconnect")
        await api.disconnectIntegration("codex", signal);
      if (codexFlowGeneration.current !== generation) return;
      await startAndResolveCodexLogin(controller, generation);
    } catch (reason) {
      if (codexFlowGeneration.current !== generation) return;
      // POST can commit while its response is lost, and an already-running
      // flow is not an error when the user is merely reopening its view.
      try {
        if (await adoptCurrentCodexLogin(controller, generation)) return;
      } catch {
        // Preserve the original actionable error when ambiguity cannot be
        // resolved against the server.
      }
      if (codexFlowGeneration.current !== generation) return;
      setError(message(reason));
      leaveCodexLogin();
    }
  };
  const cancelCodexConnection = async (restart = false) => {
    if (!codexLogin || codexCancelRequests.current.has(codexLogin.id)) return;
    if (restart && codexRestartOperation.current?.phase === "retry_ready") {
      codexRestartOperation.current = {
        previousID: codexLogin.id,
        phase: "starting_replacement",
        resolveUntil: Date.now() + 10_000,
      };
      setError("");
      setCodexLogin((current) =>
        current ? { ...current, status: "canceling" } : current,
      );
      return;
    }
    codexRestartOperation.current = restart
      ? { previousID: codexLogin.id, phase: "canceling_previous" }
      : null;
    if (restart) setError("");
    codexCancelRequests.current.add(codexLogin.id);
    const generation = codexFlowGeneration.current;
    const id = codexLogin.id;
    setCodexLogin((current) =>
      current?.id === id ? { ...current, status: "canceling" } : current,
    );
    try {
      await api.cancelCodexLogin(id, AbortSignal.timeout(10_000));
    } catch (reason) {
      if (codexFlowGeneration.current === generation) setError(message(reason));
    } finally {
      codexCancelRequests.current.delete(id);
    }
  };
  useProtectedRead(() => {
    const generation = codexFlowGeneration.current;
    const controller = new AbortController();
    codexFlowRequest.current = controller;
    const signal = AbortSignal.any([
      controller.signal,
      AbortSignal.timeout(10_000),
    ]);
    void api
      .currentCodexLogin(signal)
      .then((result) => {
        if (
          codexFlowGeneration.current === generation &&
          result?.login &&
          isActiveCodexLogin(result.login)
        ) {
          setCodexLogin(result.login);
        }
      })
      .catch(() => {});
    return () => {
      controller.abort();
      codexFlowGeneration.current++;
    };
  }, []);
  useProtectedRead(() => {
    if (!codexLogin || !isActiveCodexLogin(codexLogin)) return;
    const flowID = codexLogin.id;
    const generation = codexFlowGeneration.current;
    const controller = new AbortController();
    codexFlowRequest.current = controller;
    let timer = 0;
    let active = true;
    const poll = async () => {
      // Steady observation must leave room for user commands in the ingress
      // 30/minute background budget. Short cancellation/restart transitions
      // may use its burst, but a waiting terminal can remain open indefinitely.
      let nextPollDelay =
        codexLogin.status === "canceling" || codexRestartOperation.current
          ? 1_000
          : 3_000;
      try {
        const signal = AbortSignal.any([
          controller.signal,
          AbortSignal.timeout(10_000),
        ]);
        // Once the old generation is confirmed canceled and the replacement
        // POST has been sent, its result belongs to the replacement resolver.
        // The old in-memory flow may disappear when the backend restarts.
        if (
          codexRestartOperation.current?.previousID === flowID &&
          codexRestartOperation.current.phase === "starting_replacement"
        ) {
          const resolveUntil = codexRestartOperation.current.resolveUntil ?? 0;
          const remaining = resolveUntil - Date.now();
          if (remaining <= 0) {
            rejectCodexRestart(
              codexLogin,
              new Error(
                "The replacement sign-in could not be confirmed. Try again.",
              ),
              generation,
            );
            return;
          }
          let existing = false;
          try {
            existing = await adoptCurrentCodexLogin(
              controller,
              generation,
              flowID,
              Math.min(10_000, remaining),
            );
          } catch (reason) {
            if (Date.now() >= resolveUntil) {
              rejectCodexRestart(
                codexLogin,
                new Error(
                  "The replacement sign-in could not be confirmed. Try again.",
                ),
                generation,
              );
            } else if (active && codexFlowGeneration.current === generation) {
              setError(message(reason));
            }
            return;
          }
          if (existing) {
            finishCodexRestart(flowID, generation);
            return;
          }
          codexRestartOperation.current = {
            previousID: flowID,
            phase: "resolving_replacement",
            resolveUntil,
          };
          try {
            const startRemaining = resolveUntil - Date.now();
            if (startRemaining <= 0) {
              rejectCodexRestart(
                codexLogin,
                new Error(
                  "The replacement sign-in could not be confirmed. Try again.",
                ),
                generation,
              );
              return;
            }
            const resolved = await startAndResolveCodexLogin(
              controller,
              generation,
              flowID,
              resolveUntil,
            );
            if (resolved) finishCodexRestart(flowID, generation);
          } catch (reason) {
            if (
              reason instanceof APIError &&
              reason.status === 429 &&
              reason.code === "rate_limited"
            ) {
              rejectCodexRestart(codexLogin, reason, generation);
              return;
            }
            throw reason;
          }
          return;
        }
        if (
          codexRestartOperation.current?.previousID === flowID &&
          codexRestartOperation.current.phase === "resolving_replacement"
        ) {
          const resolveUntil = codexRestartOperation.current.resolveUntil ?? 0;
          const remaining = resolveUntil - Date.now();
          if (remaining <= 0) {
            rejectCodexRestart(
              codexLogin,
              new Error(
                "The replacement sign-in could not be confirmed. Try again.",
              ),
              generation,
            );
            return;
          }
          try {
            const resolved = await adoptCurrentCodexLogin(
              controller,
              generation,
              flowID,
              Math.min(10_000, remaining),
            );
            if (resolved) {
              finishCodexRestart(flowID, generation);
            } else if (Date.now() >= resolveUntil) {
              rejectCodexRestart(
                codexLogin,
                new Error(
                  "The replacement sign-in could not be confirmed. Try again.",
                ),
                generation,
              );
            }
          } catch (reason) {
            if (Date.now() >= resolveUntil) {
              rejectCodexRestart(
                codexLogin,
                new Error(
                  "The replacement sign-in could not be confirmed. Try again.",
                ),
                generation,
              );
            } else if (active && codexFlowGeneration.current === generation) {
              setError(message(reason));
            }
          }
          return;
        }
        // If the workspace no longer projects this login, read its exact ID
        // so completed cleanup can end the open sign-in view.
        const next =
          workspaceLive.current && workspaceLogin.current?.id === flowID
            ? workspaceLogin.current
            : (await api.codexLogin(flowID, signal)).login;
        if (!active || codexFlowGeneration.current !== generation) return;
        if (next.status === "connected") {
          codexRestartOperation.current = null;
          await refresh(signal);
          if (codexFlowGeneration.current === generation) {
            setCodexLogin(next);
            leaveCodexLogin();
          }
          return;
        }
        if (
          next.status === "canceled" &&
          codexFlowGeneration.current === generation
        ) {
          if (codexRestartOperation.current?.previousID === flowID) {
            if (codexRestartOperation.current.phase === "canceling_previous") {
              codexRestartOperation.current = {
                previousID: flowID,
                phase: "starting_replacement",
                resolveUntil: Date.now() + 10_000,
              };
            }
            return;
          }
          setCodexLogin(next);
          leaveCodexLogin();
          return;
        }
        if (
          next.status === "failed" &&
          codexRestartOperation.current?.previousID === flowID &&
          codexRestartOperation.current.phase === "canceling_previous"
        ) {
          // A temporary Cancel failure leaves the durable generation failed
          // and still reserved. Preserve the cleanup obligation as explicit
          // UI operation state; the server read model does not need to carry
          // a presentation-only restart flag.
          codexRestartOperation.current = {
            previousID: flowID,
            phase: "cleanup_required",
          };
          setCodexLogin({ ...next, restart_required: true });
          return;
        }
        if (!active || codexFlowGeneration.current !== generation) return;
        setCodexLogin(next);
      } catch (reason) {
        if (
          reason instanceof APIError &&
          reason.status === 404 &&
          codexRestartOperation.current?.previousID === flowID &&
          codexRestartOperation.current.phase === "canceling_previous"
        ) {
          try {
            const resolved = await adoptCurrentCodexLogin(
              controller,
              generation,
              flowID,
            );
            if (resolved) {
              finishCodexRestart(flowID, generation);
            } else if (active && codexFlowGeneration.current === generation) {
              codexRestartOperation.current = {
                previousID: flowID,
                phase: "starting_replacement",
                resolveUntil: Date.now() + 10_000,
              };
            }
            return;
          } catch (currentReason) {
            // The exact-flow endpoint distinguishes confirmed absence (404)
            // from dependency failure (503). A failed authoritative current
            // read is still unknown, so keep observing instead of creating a
            // replacement blindly.
            reason = currentReason;
          }
        }
        if (
          reason instanceof APIError &&
          reason.status === 404 &&
          codexRestartOperation.current?.previousID !== flowID
        ) {
          if (active && codexFlowGeneration.current === generation) {
            setCodexLogin(null);
            leaveCodexLogin();
            void refresh();
          }
          return;
        }
        if (reason instanceof APIError && reason.status === 429) {
          nextPollDelay = Math.max(3_000, reason.retryAfterMs);
        }
        if (active && codexFlowGeneration.current === generation)
          setError(message(reason));
      } finally {
        if (active && codexFlowGeneration.current === generation)
          timer = window.setTimeout(poll, nextPollDelay);
      }
    };
    const updated = () => {
      window.clearTimeout(timer);
      void poll();
    };
    window.addEventListener("pandbox-codex-login-updated", updated);
    timer = window.setTimeout(poll, 1_000);
    return () => {
      active = false;
      controller.abort();
      window.clearTimeout(timer);
      window.removeEventListener("pandbox-codex-login-updated", updated);
    };
  }, [codexLogin?.id, codexLogin?.status, codexLoginOpen]);
  useProtectedRead(() => {
    const controller = new AbortController();
    void refresh(controller.signal);
    return () => controller.abort();
  }, []);
  const repositoryIDs = [
    ...new Set(
      sandboxes
        .map((item) => item.repository_id)
        .filter((id): id is string => Boolean(id)),
    ),
  ]
    .sort()
    .join("|");
  useProtectedRead(() => {
    repositoryLookupGeneration.current++;
    const previous = repositoryLookups.current;
    if (previous) {
      previous.controller.abort();
      for (const timer of previous.timers) window.clearTimeout(timer);
    }
    repositoryLookups.current = null;
    if (!anySourceConnected(integrations) || !repositoryIDs) return;
    const generation = repositoryLookupGeneration.current;
    const session = {
      controller: new AbortController(),
      timers: new Set<number>(),
    };
    repositoryLookups.current = session;
    const ids = repositoryIDs
      .split("|")
      .filter(
        (id) =>
          !knownRepositoriesRef.current.some(
            (repository) => String(repository.id) === id,
          ),
      );
    let cursor = 0;
    const current = () =>
      repositoryLookupGeneration.current === generation &&
      repositoryLookups.current === session &&
      !session.controller.signal.aborted;
    const lookup = async (id: string) => {
      const controller = new AbortController();
      const abort = () => controller.abort();
      session.controller.signal.addEventListener("abort", abort, {
        once: true,
      });
      let timer = 0;
      try {
        const timeout = new Promise<never>((_, reject) => {
          timer = window.setTimeout(() => {
            controller.abort();
            reject(
              new DOMException("Repository lookup timed out", "TimeoutError"),
            );
          }, 5_000);
          session.timers.add(timer);
        });
        const result = await Promise.race([
          api.repository(id, controller.signal, "display"),
          timeout,
        ]);
        if (!current()) return;
        setKnownRepositories((repositories) =>
          repositories.some(
            (repository) => repository.id === result.repository.id,
          )
            ? repositories
            : [...repositories, result.repository],
        );
      } catch {
        /* A repository ID remains usable as its numeric fallback. */
      } finally {
        window.clearTimeout(timer);
        session.timers.delete(timer);
        session.controller.signal.removeEventListener("abort", abort);
      }
    };
    const worker = async () => {
      while (cursor < ids.length && current()) await lookup(ids[cursor++]);
    };
    void Promise.all(Array.from({ length: Math.min(3, ids.length) }, worker));
    return () => {
      session.controller.abort();
      for (const timer of session.timers) window.clearTimeout(timer);
      session.timers.clear();
    };
  }, [integrations.gitlab, integrations.github, repositoryIDs]);
  const activeSandboxIDs = sandboxes
    .filter(
      (value) =>
        value.status !== "deleted" &&
        ((tabs[value.id] ?? []).some(
          (tab) =>
            isAgentTab(tab) &&
            tab.state !== "ended",
        ) ||
          // A headless sandbox has no agent tabs: the durations of its
          // execution grow from the same clock.
          (value.launch_mode === "headless" &&
            ((value.active_executions ?? 0) > 0 ||
              Boolean(value.execution_observation)))),
    )
    .map((value) => value.id)
    .sort()
    .join("|");
  useEffect(() => {
    if (!activeSandboxIDs) return;
    setAgentNow(Date.now());
    const timer = window.setInterval(() => setAgentNow(Date.now()), 1_000);
    return () => window.clearInterval(timer);
  }, [activeSandboxIDs]);
  const [viewedSandbox, setViewedSandbox] = useState<Session | null>(null);
  const viewedHeadless = viewedSandbox?.launch_mode === "headless" ? viewedSandbox : null;
  const cancelledCreations = useRef(new Set<string>());
  const archiveRoute = route.kind === "sandbox" && route.historyId !== undefined;
  const sandboxGone = Boolean(routedSandbox && sandboxTombstones.current.has(routedSandbox));
  const closedTab = Boolean(routedTab && terminalClosedIDs.current.has(routedTab));
  const sandbox = !activeCreation && !sandboxGone ? sandboxes.find((item) => item.id === routedSandbox) : undefined;
  const tab = sandbox && selectedTab && !closedTab && canViewWorkspaceTab(sandbox)
    ? (tabs[sandbox.id] ?? []).find((item) => item.id === selectedTab && isWorkspaceTab(item, sandbox.id) && !item.closed_at)
    : undefined;
  const needsSandbox = Boolean(routedSandbox && !sandbox &&
    (!sandboxGone || archiveRoute && viewedHeadless?.id !== routedSandbox));
  const needsTab = Boolean(routedTab && sandbox && canViewWorkspaceTab(sandbox) && !tab && !closedTab);
  const initialTabToRead = route.kind === "sandbox" && displayedInitialTab?.sandboxId === route.sandboxId &&
    (creation?.key !== displayedInitialTab.key || !creation.cancelRequested) ? displayedInitialTab.terminalId : null;
  const tabToRead = routedTab ?? initialTabToRead;
  const needsTabRead = needsTab || Boolean(initialTabToRead && sandbox && canViewWorkspaceTab(sandbox) &&
    !terminalClosedIDs.current.has(initialTabToRead) && !(tabs[sandbox.id] ?? []).some((item) => item.id === initialTabToRead));
  const routeSnapshot = workspaceSnapshotGeneration.current;
  const sandboxRemoval = routedSandbox ? sandboxRemovedAt.current.get(routedSandbox) : undefined;
  const tabRemoval = tabToRead ? terminalRemovedAt.current.get(tabToRead) : undefined;
  const [routeAttempt, retryRoute] = useState(0);
  const [routeReadError, setRouteReadError] = useState<{ revision: number; message: string }>();
  const markSandboxDeleted = (id: string) => {
    sandboxTombstones.current.add(id);
    if (addressSession.current === id) addressSession.current = undefined;
    setSandboxes((current) => current.filter((item) => item.id !== id));
  };
  useProtectedRead(() => {
    if (!workspaceAuthoritative || activeCreation || !routedSandbox || (!needsSandbox && !needsTabRead)) return;
    const controller = new AbortController();
    const signal = AbortSignal.any([controller.signal, AbortSignal.timeout(5_000)]);
    const authGeneration = currentAuthGeneration();
    const currentRead = () => !controller.signal.aborted && isCurrentRoute(routeRevision) &&
      accessSnapshot().phase === "ready" && currentAuthGeneration() === authGeneration &&
      workspaceConnectionState.current === "live" &&
      workspaceSnapshotGeneration.current === routeSnapshot &&
      sandboxRemovedAt.current.get(routedSandbox) === sandboxRemoval &&
      (archiveRoute || !sandboxTombstones.current.has(routedSandbox)) &&
      (needsSandbox ? !latestWorkspace.current?.sessions.some((item) => item.id === routedSandbox) :
        tabToRead && terminalRemovedAt.current.get(tabToRead) === tabRemoval && !terminalClosedIDs.current.has(tabToRead) &&
        !latestWorkspace.current?.terminals[routedSandbox]?.some((item) => item.id === tabToRead && isWorkspaceTab(item, routedSandbox)));
    setRouteReadError(undefined);
    const resolve = async () => {
      try {
        if (needsSandbox) {
          const { session } = await api.session(routedSandbox, signal);
          if (!currentRead()) return;
          signal.throwIfAborted();
          if (session.id !== routedSandbox) throw new Error("Sandbox lookup returned another sandbox");
          if (session.status === "deleted") {
            if (archiveRoute && session.launch_mode === "headless") {
              setViewedSandbox(session);
            } else if (archiveRoute) {
              setRouteReadError({ revision: routeRevision, message: "This conversation is unavailable." });
            }
            markSandboxDeleted(routedSandbox);
          } else {
            addressSession.current = session.id;
            setSandboxes((rows) => {
              if (!currentRead()) return rows;
              const existing = rows.find((item) => item.id === session.id);
              return existing ? rows.map((item) => item.id === session.id ? mergeSessionProjection(item, session) : item) : [...rows, session];
            });
          }
        } else if (tabToRead) {
          const { terminal } = await api.terminal(tabToRead, signal);
          if (!currentRead()) return;
          signal.throwIfAborted();
          if (terminal.id !== tabToRead || !isWorkspaceTab(terminal, routedSandbox)) throw new Error("Tab lookup did not match this sandbox");
          if (terminal.closed_at) {
            confirmTerminalClosed(tabToRead, routedSandbox);
            setTabs((rows) => ({ ...rows, [routedSandbox]: (rows[routedSandbox] ?? []).filter((item) => item.id !== tabToRead) }));
          } else {
            const paged = pagedTabIDs.current[routedSandbox] ?? new Set<string>();
            paged.add(tabToRead);
            pagedTabIDs.current[routedSandbox] = paged;
            setTabs((rows) => {
              if (!currentRead()) return rows;
              const entries = rows[routedSandbox] ?? [];
              const next = entries.some((item) => item.id === tabToRead)
                ? entries.map((item) => item.id === tabToRead ? mergeTerminalResource(terminal, item, "workspace") : item)
                : [...entries, terminal];
              return { ...rows, [routedSandbox]: next };
            });
          }
        }
      } catch (reason) {
        if (!currentRead() || isAuthInterruption(reason)) return;
        if (reason instanceof APIError && reason.status === 404) {
          if (needsSandbox) {
            markSandboxDeleted(routedSandbox);
            if (archiveRoute) setRouteReadError({ revision: routeRevision, message: "This conversation is unavailable." });
          }
          else if (tabToRead) {
            confirmTerminalClosed(tabToRead, routedSandbox);
            setTabs((rows) => ({ ...rows, [routedSandbox]: (rows[routedSandbox] ?? []).filter((item) => item.id !== tabToRead) }));
          }
        } else {
          setRouteReadError({ revision: routeRevision, message: needsSandbox ? "The sandbox could not be loaded." : "The tab could not be loaded." });
        }
      }
    };
    void resolve();
    return () => controller.abort();
  }, [routeRevision, routedSandbox, tabToRead, routeAttempt, routeSnapshot, sandboxRemoval, tabRemoval, needsSandbox, needsTabRead, activeCreation, workspaceAuthoritative, archiveRoute]);

  // Remember the open sandbox: what it was decides what to show once the workspace removes it.
  useEffect(() => {
    setViewedSandbox(previous => sandbox ?? (previous?.id === selectedSandbox ? previous : null));
  }, [sandbox, selectedSandbox]);
  const archivedHeadless = useMemo(() => sandboxGone && archiveRoute && viewedHeadless?.id === selectedSandbox
    ? { ...viewedHeadless, status: "deleted" } : undefined, [sandboxGone, archiveRoute, viewedHeadless, selectedSandbox]);
  const headless = sandbox?.launch_mode === "headless" ? sandbox : archivedHeadless;
  const deletions = useDeletionOutcomes(sandboxes, sandbox?.id);
  const acceptDeletion = (id: string, operation?: string) => {
    deletions.accept(id, operation);
    // A new session or a sign-in already covers the page.
    if (activeCreation || codexLoginOpen) return;
    const shown = currentRoute.current.route;
    const open = shown.kind === "terminal" || (shown.kind === "sandbox" && shown.historyId === undefined);
    // Only Questions says how the deletion went. Without it the page of the sandbox stays and does.
    if (open && shown.sandboxId === id && questionsAvailable(sandboxes, questions, id)) navigate({ kind: "questions" }, "replace");
  };
  tabDeletion.current = acceptDeletion;

  useEffect(() => {
    if (!workspaceAuthoritative || accessSuspended || !isCurrentRoute(routeRevision) || activeCreation || codexLoginOpen) return;
    const closed = terminalClosedIDs.current;
    const removed = sandboxGone && !archiveRoute;
    const deletedHere = Boolean(routedSandbox && deletions.startedHere(routedSandbox));
    if (removed && viewedSandbox?.id === routedSandbox && !cancelledCreations.current.has(viewedSandbox.id) &&
      (deletedHere || !isAutomaticCleanup(viewedSandbox))) {
      if (!deletedHere) deletions.announce(viewedSandbox);
      navigate(questionsAvailable(sandboxes, questions, viewedSandbox.id) ? { kind: "questions" } : firstWorkspaceRoute(sandboxes, tabs, closed), "replace");
    } else if (route.kind === "workspace" || removed) {
      const next = firstWorkspaceRoute(sandboxes, tabs, closed);
      if (navigate(next, "replace") && routeRevision === 0 && route.kind === "workspace" && next.kind === "sandbox") {
        const item = sandboxes.find(session => session.id === next.sandboxId);
        if (item && opensFeed(item, route)) startInitialFeed(item.id, "home");
      }
    } else if (route.kind === "terminal" && sandbox && (sandbox.launch_mode === "headless" || sandbox.incompatibility)) {
      navigate({ kind: "sandbox", sandboxId: sandbox.id }, "replace");
    } else if (closedTab && sandbox) {
      navigate(firstSandboxRoute(sandbox, tabs[sandbox.id] ?? [], closed), "replace");
    }
  }, [route, routeRevision, isCurrentRoute, navigate, accessSuspended, sandboxGone, viewedSandbox, archiveRoute, closedTab, sandbox, sandboxes, tabs, activeCreation, codexLoginOpen, workspaceAuthoritative]);
  const selectTab = (sessionID: string, terminalID: string) => {
    const target = sandboxes.find((item) => item.id === sessionID);
    const next: WorkspaceRoute = !target || !canViewWorkspaceTab(target) ||
      (creationRef.current?.sessionId === sessionID && creationRef.current.cancelRequested)
      ? { kind: "sandbox", sandboxId: sessionID }
      : { kind: "terminal", sandboxId: sessionID, terminalId: terminalID };
    if (!navigate(next)) return false;
    clearPendingCreationView();
    leaveCodexLoginForNavigation();
    return true;
  };
  const updateTab = useCallback(
    (value: TerminalResource, source: TerminalUpdateSource = "runtime") => {
      setTabs((current) => {
        const existing = current[value.session_id] ?? [];
        const next = existing
          .map((item) =>
            item.id === value.id
              ? mergeTerminalResource(item, value, source)
              : item,
          )
          .filter((item) => !item.closed_at);
        return { ...current, [value.session_id]: next };
      });
      setPendingCloses((current) => {
        if (value.closed_at) {
          const next = { ...current };
          delete next[value.id];
          return next;
        }
        if (value.close_operation_id)
          return { ...current, [value.id]: value.session_id };
        return current;
      });
      if (value.closed_at) confirmTerminalClosed(value.id, value.session_id);
    },
    [confirmTerminalClosed],
  );
  const closeTab = useTabClose(
    useCallback((value: TerminalResource) => updateTab(value, "mutation"), [updateTab]),
    setTabCloseQuestion,
    useCallback(() => setError("Tab close is still pending. Check its status or retry Close tab."), []),
    useCallback((id: string) => tabDeletion.current(id), []),
  );
  const rename = useTerminalRename(
    (value) => updateTab(value, "mutation"),
    owner.id,
  );
  const applySessionMetadata = useCallback((saved: Session) => {
    setSandboxes(current => current.map(item => mergeSessionMetadata(item, saved)));
  }, []);
  const sessionRename = useTitleRename(async (id, title) => (await api.renameSession(id, title)).session,
    applySessionMetadata, owner.id);
  useEffect(() => {
    rename.cancel();
    sessionRename.cancel();
  }, [selectedSandbox, selectedTab, settings, rename.cancel, sessionRename.cancel]);
  const [retainedDelete, setRetainedDelete] = useState<Session | null>(null);
  const cancelRetainedDelete = () => closeModalWithMobileFocus(() => setRetainedDelete(null));
  const applySandboxDeletion = (
    target: Session,
    result: SandboxDeleteResult,
  ) => {
    acceptDeletion(target.id, result?.session?.operation_id);
    if (result?.session && result.session.status !== "deleted") {
      setSandboxes((current) =>
        current.map((item) =>
          item.id === target.id
            ? mergeSessionProjection(item, result.session!)
            : item,
        ),
      );
    } else {
      const pending = creationRef.current;
      if (pending?.sessionId === target.id) retireCreation(pending.key);
      markSandboxDeleted(target.id);
    }
    void refresh();
  };
  const observeSandboxDeletion = (id: string, session?: Session) => {
    if (!session || session.status === "deleted" || isDeleting(session)) acceptDeletion(id, session?.operation_id);
    if (session && session.status !== "deleted") {
      setSandboxes((current) =>
        current.map((item) =>
          item.id === id ? mergeSessionProjection(item, session) : item,
        ),
      );
    } else {
      markSandboxDeleted(id);
    }
  };
  const removeSandbox = useSandboxDeletion({
    accepted: applySandboxDeletion,
    observed: observeSandboxDeletion,
    closeReport: setCloseReport,
    notice: setError,
  });
  const deleteSandbox = async (target: Session, force = false) => {
    if (
      (target.incompatibility ||
        target.status === "failed" ||
        target.deletion_error ||
        target.deletion_phase ||
        target.status === "checking_close" ||
        target.status === "deleting") &&
      !force
    ) {
      setRetainedDelete(target);
      return;
    }
    await deletions.request(target.id, () => removeSandbox(target, force));
  };
  const canOpenTab = (item: Session) =>
    item.launch_mode !== "headless" &&
    item.status === "ready" &&
    item.ready_for_work !== false &&
    !(
      creationRef.current?.sessionId === item.id &&
      creationRef.current.cancelRequested
    ) &&
    (tabs[item.id] ?? []).filter((value) => value.state !== "ended").length <
      (terminalLimits[item.id] ?? 1);
  const loadMoreTabs = async (sessionID: string) => {
    if (
      sandboxes.find((item) => item.id === sessionID)?.launch_mode ===
      "headless"
    )
      return;
    const cursor = tabCursors[sessionID];
    if (!cursor || loadingTabPages.current.has(sessionID)) return;
    loadingTabPages.current.add(sessionID);
    setTabPageLoads((current) => ({ ...current, [sessionID]: true }));
    setTabPageErrors((current) => ({ ...current, [sessionID]: "" }));
    const requestRevision = terminalCacheRevision.current;
    const snapshotGeneration = workspaceSnapshotGeneration.current;
    const requestToken = (tabPageRequestTokens.current.get(sessionID) ?? 0) + 1;
    tabPageRequestTokens.current.set(sessionID, requestToken);
    const requestController = new AbortController();
    tabPageControllers.current.set(sessionID, requestController);
    const currentRequest = () =>
      tabPageRequestTokens.current.get(sessionID) === requestToken &&
      workspaceSnapshotGeneration.current === snapshotGeneration;
    try {
      const page = await api.terminals(
        sessionID,
        false,
        cursor,
        requestController.signal,
      );
      if (!currentRequest()) return;
      const paged = pagedTabIDs.current[sessionID] ?? new Set<string>();
      const accepted = (page.terminals ?? []).filter(
        (value) =>
          !value.closed_at &&
          !terminalClosedIDs.current.has(value.id) &&
          (terminalRemovedAt.current.get(value.id) ?? 0) <= requestRevision,
      );
      for (const value of accepted) paged.add(value.id);
      pagedTabIDs.current[sessionID] = paged;
      setTabs((current) => {
        if (!currentRequest()) return current;
        const existing = current[sessionID] ?? [];
        const known = new Set(existing.map((value) => value.id));
        return {
          ...current,
          [sessionID]: [
            ...existing,
            ...accepted.filter(
              (value) =>
                !value.closed_at &&
                !terminalClosedIDs.current.has(value.id) &&
                !known.has(value.id),
            ),
          ],
        };
      });
      setTabCursors((current) =>
        currentRequest()
          ? { ...current, [sessionID]: page.next_cursor }
          : current,
      );
    } catch (reason) {
      if (!currentRequest()) return;
      const detail = message(reason);
      setTabPageErrors((current) => ({ ...current, [sessionID]: detail }));
      setError(detail);
    } finally {
      if (tabPageRequestTokens.current.get(sessionID) === requestToken) {
        if (tabPageControllers.current.get(sessionID) === requestController)
          tabPageControllers.current.delete(sessionID);
        loadingTabPages.current.delete(sessionID);
        setTabPageLoads((current) => ({ ...current, [sessionID]: false }));
      }
    }
  };
  const loadMoreSessions = async () => {
    const queue = sandboxes.filter(sandbox =>
      sandbox.launch_mode !== "headless" && !sandbox.incompatibility && tabCursors[sandbox.id],
    ).map(sandbox => sandbox.id);
    let index = 0;
    await Promise.all(
      Array.from({ length: Math.min(3, queue.length) }, async () => {
        while (index < queue.length) {
          const id = queue[index++];
          await loadMoreTabs(id);
        }
      }),
    );
  };
  const beginCreate = (submission: SandboxSubmission) => {
    if (isPageRoute(currentRoute.current.route) && !navigate({ kind: "workspace" })) return;
    const key = newIdentity();
    const selected = knownRepositories.find(
      (item) => String(item.id) === submission.draft.repository,
    );
    const repository = selected?.path_with_namespace;
    const pending: PendingCreation = {
      owner: owner.id,
      key,
      initialOperation: `initial-${key}`,
      initialTitle: initialTabTitle(submission.draft.launch, repository),
      draft: submission.draft,
      ...(submission.headless ? { headless: submission.headless } : {}),
      ...(submission.headless && submission.peer ? { peer: submission.peer } : {}),
      ...(submission.headless && submission.messenger ? { messenger: submission.messenger } : {}),
      // Off is a choice too: it must not become the last sandbox's On.
      ...(submission.headless ? { askQuestions: submission.askQuestions === true } : {}),
      ...(submission.classic ? { classic: submission.classic } : {}),
      ...(selected ? { repositorySource: selected.source } : {}),
      state: "submitting",
    };
    publishCreation(pending);
    setRetryLaunch(undefined);
    setNewSandbox(false);
    selectPendingCreation(pending);
  };
  useEffect(() => {
    if (creation?.state !== "submitting" && creation?.state !== "checking") return;
    let disposed = false;
    let requestController: AbortController | null = null;
    const accept = ({ sessionId, session }: Awaited<ReturnType<typeof requestCreation>>) => {
      diagnoseConnection("creation_accepted", {
        endpoint_category: "sandbox_creation",
        operation_id: creation.initialOperation,
        sandbox_id: sessionId,
        outcome: "accepted",
        acceptance_source: "http",
      });
      const latest = creationRef.current?.key === creation.key ? creationRef.current : creation;
      const accepted = acceptCreation(latest, sessionId);
      publishCreation(accepted);
      advanceAcceptedCreation(accepted, advanceCreation, retireCreation);
      if (session) setSandboxes(current => [
        mergeSessionProjection(current.find(item => item.id === sessionId), session),
        ...current.filter(item => item.id !== sessionId),
      ]);
    };
    const submit = async () => {
      let checking = creation.state === "checking";
      let retryAttempt = 0;
      let retryAfter = 0;
      while (!disposed) {
        if (checking) {
          setCreation((current) =>
            current?.key === creation.key
              ? { ...current, state: "checking" }
              : current,
          );
          const exponential = Math.min(
            30_000,
            1_000 * 2 ** Math.min(retryAttempt++, 5),
          );
          const delay = Math.max(
            retryAfter,
            exponential + Math.floor(exponential * 0.2 * Math.random()),
            automaticNetworkDelay(Date.now()),
          );
          await new Promise((resolve) => window.setTimeout(resolve, delay));
          if (disposed) return;
        }
        try {
          const pending = creationRef.current?.key === creation.key ? creationRef.current : creation;
          const repositorySource = await resolveCreationRepository(pending);
          if (disposed) return;
          requestController = new AbortController();
          const requestTimeout = window.setTimeout(
            () => requestController?.abort("request_timeout"),
            10_000,
          );
          let receipt: Awaited<ReturnType<typeof requestCreation>>;
          try {
            // Persist before dispatch: an absent reply is not a rejected creation.
            const latest = creationRef.current;
            if (!latest || latest.key !== creation.key) return;
            const dispatched = { ...latest, repositorySource, requestDispatched: true };
            publishCreation(dispatched);
            receipt = await requestCreation(dispatched, requestController.signal);
          } finally {
            window.clearTimeout(requestTimeout);
            requestController = null;
          }
          if (disposed || retiredCreations.current.has(creation.key)) return;
          saveAccepted(owner.id, creation.draft);
          accept(receipt);
          return;
        } catch (reason) {
          if (disposed || retiredCreations.current.has(creation.key)) return;
          const observed = observedCreation(creation, reason);
          if (observed) {
            accept(observed);
            return;
          }
          if (
            reason instanceof APIError &&
            (reason.code === "codex_connection_required" ||
              reason.code === "codex_connection_unavailable")
          ) {
            if (creationRef.current?.cancelRequested) {
              retireCreation(creation.key);
              clearPendingCreationView(creation.key);
              return;
            }
            const returnToDraft = ownsPendingCreation(creation.key);
            const revision = currentRoute.current.revision;
            const dialogRevision = localCreationRef.current?.dialogRevision;
            saveDraft(owner.id, creation.draft);
            savePending(owner.id, null);
            setCreation(null);
            clearPendingCreationView(creation.key);
            await refresh();
            if (returnToDraft && newSandboxRevision.current === dialogRevision && isCurrentRoute(revision) && accessSnapshot().phase === "ready") {
              const agent = creation.headless ?? creation.classic;
              setRetryLaunch(agent ? {mode: creation.classic ? "classic" : "headless", agent,
                ...(creation.peer ? { peer: creation.peer } : {}),
                ...(creation.messenger ? { messenger: creation.messenger } : {}),
                ...(creation.headless ? { askQuestions: creation.askQuestions === true } : {})} : undefined);
              setNewSandbox(true);
            }
            return;
          }
          if (
            reason instanceof APIError &&
            reason.status >= 400 &&
            reason.status < 500
          ) {
            if (creationRef.current?.cancelRequested) {
              retireCreation(creation.key);
              clearPendingCreationView(creation.key);
              return;
            }
            const failed = {
              ...(creationRef.current?.key === creation.key
                ? creationRef.current
                : creation),
              state: "failed" as const,
              error: message(reason),
              sandboxLimit: refusedSandboxLimit(reason),
            };
            publishCreation(failed);
            return;
          }
          retryAfter = reason instanceof APIError ? reason.retryAfterMs : 0;
          checking = true;
        }
      }
    };
    void submit();
    return () => {
      disposed = true;
      const current = creationRef.current;
      requestController?.abort(
        current?.key === creation.key && current.sessionId
          ? "workspace_accepted"
          : "submission_disposed",
      );
    };
  }, [creation?.key, creation?.sessionId]);
  const cancelCreation = () => {
    const current = creationRef.current;
    if (!current) return;
    const currentSession = sandboxes.find(
      (item) => item.id === current.sessionId,
    );
    if (
      !current.cancelRequested &&
      (current.state === "ready" ||
        (currentSession?.status === "failed" &&
          !isUnfinishedCreation(currentSession)))
    )
      return;
    if (
      !current.sessionId &&
      !current.requestDispatched &&
      current.state === "submitting"
    ) {
      retireCreation(current.key);
      clearPendingCreationView(current.key);
      return;
    }
    if (!current.sessionId && current.state === "failed") {
      // A definite pre-acceptance rejection cannot own Docker resources.
      retireCreation(current.key);
      clearPendingCreationView(current.key);
      return;
    }
    publishCreation({ ...current, cancelRequested: true, error: undefined });
    setCancelAttempt((value) => value + 1);
  };
  useEffect(() => {
    if (
      !creation?.sessionId ||
      (creation.state === "ready" && !creation.cancelRequested)
    )
      return;
    if (sandboxTombstones.current.has(creation.sessionId)) {
      retireCreation(creation.key);
    }
    // Deleting is an accepted intent, not proof that cleanup has completed.
  }, [creation?.sessionId, creation?.state, sandboxes, retireCreation]);
  const cancelAcceptedCreation = async (id: string, stopped = () => false) => {
    cancelledCreations.current.add(id);
    try {
      const deadline = new AbortController();
      const timeout = window.setTimeout(() => deadline.abort(), 8000);
      let result;
      try {
        result = await api.cancelCreation(id, deadline.signal);
      } finally {
        window.clearTimeout(timeout);
      }
      if (stopped()) return false;
      if (!result || result.session?.status === "deleted") {
        markSandboxDeleted(id);
        return true;
      }
      if (result.session)
        setSandboxes((current) =>
          current.map((item) =>
            item.id === id
              ? mergeSessionProjection(item, result.session!)
              : item,
          ),
        );
      return false;
    } catch (reason) {
      const gone = reason instanceof APIError && reason.status === 404 && reason.code === "not_found";
      // The sandbox stays, so a later deletion is news again.
      if (!gone) cancelledCreations.current.delete(id);
      if (stopped()) return false;
      if (reason instanceof APIError && reason.status === 409 && reason.code === "sandbox_already_ready") {
        setError("This sandbox is already ready. Delete it from the menu if you don’t need it.");
        return "ready" as const;
      }
      if (gone) {
        markSandboxDeleted(id);
        return true;
      }
      throw reason;
    }
  };
  useEffect(() => {
    if (
      !creation?.cancelRequested ||
      !creation.sessionId ||
      cancellationRequests.current.has(creation.key)
    )
      return;
    const key = creation.key,
      id = creation.sessionId;
    cancellationRequests.current.add(key);
    let stopped = false;
    const run = async () => {
      try {
        const result = await cancelAcceptedCreation(id, () => stopped || retiredCreations.current.has(key));
        // A stale inventory must not restore the creation screen after a ready response.
        if (result === "ready") retiredCreations.current.add(`recovered-${id}`);
        if (result) retireCreation(key);
      } catch {
        if (stopped) return;
        const latest = creationRef.current;
        if (latest?.key === key)
          publishCreation({
            ...latest,
            error: "Cancellation could not be confirmed.",
          });
      } finally {
        cancellationRequests.current.delete(key);
      }
    };
    void run();
    // An accepted DELETE remains owned by the backend across navigation/reload.
    return () => {
      stopped = true;
    };
  }, [
    creation?.key,
    creation?.sessionId,
    creation?.cancelRequested,
    cancelAttempt,
    retireCreation,
    publishCreation,
  ]);
  const creationMissing = Boolean(
    creation?.sessionId &&
      workspaceAuthoritative &&
      !sandboxes.some((item) => item.id === creation.sessionId),
  );
  useProtectedRead(() => {
    if (
      !creation?.sessionId ||
      (creation.state === "ready" && !creation.cancelRequested) ||
      (!creation.cancelRequested && !creationMissing)
    )
      return;
    const key = creation.key,
      id = creation.sessionId;
    let stopped = false;
    const controller = new AbortController();
    let timer: number | undefined;
    const observe = async () => {
      try {
        const request = new AbortController();
        const abort = () => request.abort();
        controller.signal.addEventListener("abort", abort, { once: true });
        const timeout = window.setTimeout(abort, 5000);
        let result;
        try {
          result = await api.session(id, request.signal);
        } finally {
          window.clearTimeout(timeout);
          controller.signal.removeEventListener("abort", abort);
        }
        if (stopped) return;
        if (result.session.id !== id)
          throw new Error("Creation read-back identity mismatch.");
        if (result.session.status === "deleted") {
          retireCreation(key);
          markSandboxDeleted(id);
          return;
        }
        setSandboxes((current) => [
          mergeSessionProjection(
            current.find((item) => item.id === id),
            result.session,
          ),
          ...current.filter((item) => item.id !== id),
        ].filter((item) => !sandboxTombstones.current.has(item.id)));
      } catch (reason) {
        if (stopped) return;
        if (
          reason instanceof APIError &&
          reason.status === 404 &&
          reason.code === "not_found"
        ) {
          retireCreation(key);
          markSandboxDeleted(id);
          return;
        }
      }
      if (!stopped) timer = window.setTimeout(observe, 2000);
    };
    void observe();
    return () => {
      stopped = true;
      controller.abort();
      window.clearTimeout(timer);
    };
  }, [
    creation?.key,
    creation?.sessionId,
    creation?.cancelRequested,
    creationMissing,
    retireCreation,
  ]);
  const creationSession = creation?.sessionId
    ? sandboxes.find((item) => item.id === creation.sessionId)
    : undefined;
  const creationTab = creationSession
    ? (tabs[creationSession.id] ?? []).find(
        (item) => item.operation_id === creation?.initialOperation,
      )
    : undefined;
  const [recoveredCreation, setRecoveredCreation] =
    useState<PendingCreation | null>(null);
  const recoveredCreationRef = useRef(recoveredCreation);
  recoveredCreationRef.current = recoveredCreation;
  const unfinishedCreation = Boolean(
    route.kind === "sandbox" && sandbox &&
      sandbox.launch_mode !== "headless" &&
      !retiredCreations.current.has(`recovered-${sandbox.id}`) &&
      isUnfinishedCreation(sandbox),
  );
  useEffect(() => {
    if (route.kind !== "sandbox" || !sandbox || creation?.sessionId === sandbox.id) {
      setRecoveredCreation(null);
      return;
    }
    if (!unfinishedCreation) {
      setRecoveredCreation((current) =>
        sandbox.status === "ready" &&
        sandbox.ready_for_work !== false &&
        current?.sessionId === sandbox.id
          ? current
          : null,
      );
      return;
    }
    setRecoveredCreation((current) =>
      current?.sessionId === sandbox.id
        ? current
        : {
            owner: owner.id,
            key: `recovered-${sandbox.id}`,
            initialOperation:
              sandbox.initial_terminal?.operation_id ??
              sandbox.provisioning?.initial_terminal_operation_id ??
              "",
            sessionId: sandbox.id,
            state: "accepted",
            draft: {
              repository: sandbox.repository_id ?? "",
              launch: isAgentKind(sandbox.initial_terminal?.launch_kind) ? sandbox.initial_terminal!.launch_kind! : "terminal",
              profile: {
                id: sandbox.profile_id ?? "default",
                revision: sandbox.profile_revision ?? 1,
              },
              agentFullAccess: false,
            },
          },
    );
  }, [route.kind, sandbox, unfinishedCreation, creation?.sessionId, owner.id]);
  const recoveredSession =
    route.kind === "sandbox" && sandbox &&
    (unfinishedCreation ||
      (sandbox.status === "ready" && sandbox.ready_for_work !== false)) &&
    recoveredCreation?.sessionId === sandbox.id
      ? sandbox
      : undefined;
  const recoveredTab = recoveredSession
    ? (tabs[recoveredSession.id] ?? []).find(
        (item) => item.operation_id === recoveredCreation?.initialOperation,
      )
    : undefined;
  const createdTabRoute = useRef<{ key: string; revision: number } | null>(null);
  const displayCreation = route.kind === "sandbox" && creation?.sessionId === route.sandboxId
    ? creation
    : recoveredCreation;
  const initialTab = displayCreation === creation ? creationTab : recoveredTab;
  const displayedSandbox = displayedInitialTab && sandboxes.find((item) => item.id === displayedInitialTab.sandboxId);
  const displayInvalidated = Boolean(displayedInitialTab && (
    terminalClosedIDs.current.has(displayedInitialTab.terminalId) ||
    (initialTab?.id === displayedInitialTab.terminalId && initialTab.closed_at) ||
    sandboxTombstones.current.has(displayedInitialTab.sandboxId) ||
    (workspaceAuthoritative && displayedSandbox && (
      displayedSandbox.launch_mode === "headless" || displayedSandbox.incompatibility || displayedSandbox.deletion_phase ||
      ["failed", "deleting", "deleted", "incompatible"].includes(displayedSandbox.status)
    ))
  ));
  useEffect(() => {
    if (!displayedInitialTab || !isCurrentRoute(routeRevision)) return;
    const storedCreation = creationRef.current?.key === displayedInitialTab.key ? creationRef.current : null;
    if (displayInvalidated) {
      if (storedCreation && !storedCreation.cancelRequested) {
        const pending = loadPending(owner.id);
        if (pending?.key !== storedCreation.key || !pending.cancelRequested) retireCreation(storedCreation.key);
      } else if (!storedCreation) {
        setRecoveredCreation((current) => current?.key === displayedInitialTab.key ? null : current);
      }
      setDisplayedInitialTab(undefined);
      return;
    }
    if (route.kind === "sandbox" && displayCreation?.key === displayedInitialTab.key &&
      displayCreation.sessionId === route.sandboxId && route.sandboxId === displayedInitialTab.sandboxId &&
      !displayCreation.cancelRequested) {
      // Wait for the refreshed Workspace inventory after identity verification.
      if (accessSuspended || accessSnapshot().phase !== "ready" || !workspaceAuthoritative) return;
      if (!sandbox || !canViewWorkspaceTab(sandbox) || initialTab?.id !== displayedInitialTab.terminalId ||
        !isWorkspaceTab(initialTab, sandbox.id)) return;
      if (!navigate({ kind: "terminal", sandboxId: sandbox.id, terminalId: initialTab.id }, "replace")) return;
      if (storedCreation) createdTabRoute.current = { key: storedCreation.key, revision: currentRoute.current.revision };
      else setRecoveredCreation(null);
    }
    if (storedCreation && !storedCreation.cancelRequested) {
      const pending = loadPending(owner.id);
      if (pending?.key === storedCreation.key && !pending.cancelRequested) savePending(owner.id, null);
    }
    setDisplayedInitialTab(undefined);
  }, [accessSuspended, route, routeRevision, isCurrentRoute, sandbox, displayCreation, initialTab, displayedInitialTab,
    displayInvalidated, workspaceAuthoritative, navigate, currentRoute, owner.id, retireCreation]);
  const displayingCreatedTab = creation && creationTab?.id === selectedTab &&
    createdTabRoute.current?.key === creation.key && createdTabRoute.current.revision === routeRevision;
  const showingCreation = Boolean(
    creation && !sandboxGone && !closedTab &&
      (creation.cancelRequested ||
        !(
          creationSession?.status === "failed" &&
          (creation.state === "ready" || !isUnfinishedCreation(creationSession))
        )) &&
      ((!selectedTab && createdTabRoute.current?.key !== creation.key) || displayingCreatedTab) &&
      (selectedSandbox === `pending:${creation.key}` ||
        selectedSandbox === creation.sessionId),
  );
  const routeIsLoading = needsSandbox || needsTab || sandboxGone || closedTab ||
    (route.kind === "workspace" && !workspaceAuthoritative);
  const lookupError = routeReadError?.revision === routeRevision ? routeReadError.message : "";
  const selectCreation = () => {
    if (!creation) return false;
    if (creation.sessionId) {
      if (!navigate({ kind: "sandbox", sandboxId: creation.sessionId })) return false;
      clearPendingCreationView();
    } else {
      if (isPageRoute(currentRoute.current.route) && !navigate({ kind: "workspace" })) return false;
      selectPendingCreation(creation);
    }
    leaveCodexLoginForNavigation();
    return true;
  };
  // A question closes with its sandbox.
  const closeTarget = closeReport && sandboxes.find((item) => item.id === closeReport.id);
  const tabCloseTarget = tabCloseQuestion && sandboxes.find((item) => item.id === tabCloseQuestion.session_id);
  const modalOpen = newSandbox || Boolean(openIn) || Boolean(closeTarget) || Boolean(tabCloseTarget);
  const openSandbox = (item: Session) => {
    if (!navigate({ kind: "sandbox", sandboxId: item.id })) return false;
    openedAgain.tell(item.id);
    clearPendingCreationView();
    leaveCodexLoginForNavigation();
    if (creation?.sessionId === item.id && readyCreations.current.has(creation.key)) retireCreation(creation.key);
    return true;
  };
  const aboutActions = {
    openProfile: () => { selectSettings("profiles"); },
    newSandboxWithProfile: (profile: string) => {
      setRetryLaunch(undefined);
      setNewSandbox(true, profile);
    },
  };
  return (
    <SectionRecovery.Provider value={{
      voice, outboxes: conversationOutboxes.current,
      hasDraft: () => questions.drafts.hasDraft() || settingsDraftDirty.current || Boolean(rename.state || sessionRename.state),
      blocked: modalOpen || accessSuspended,
      reload: () => window.location.reload(),
    }}>
    <QuestionsContext.Provider value={questions}>
    <AboutSandboxActions.Provider value={aboutActions}>
      <WorkspaceConnectionStatus state={connectionBadge} />
      <WorkspaceSidebar
        owner={owner}
        sandboxes={sandboxes}
        tabs={tabs}
        repositories={knownRepositories}
        selectedSandbox={selectedSandbox}
        selectedTab={selectedTab}
        settingsSelected={Boolean(settings)}
        questions={questions.available ? { count: (questions.list?.open ?? []).filter(question => !questions.away.has(keyOf(question))).length, selected: questionsSelected, onSelect: () => selectQuestions() } : undefined}
        creation={creation}
        grouped={sidebarGrouped}
        inventoryReady={workspaceAuthoritative}
        connectionBadge={connectionBadge}
        integrations={integrations}
        runtimeSource={runtimeSource}
        now={agentNow}
        cursors={tabCursors}
        pageLoads={tabPageLoads}
        pageErrors={tabPageErrors}
        width={sidebarWidth}
        mobileOpen={mobileNavigationOpen}
        blocked={modalOpen}
        onWidth={onSidebarWidth}
        onWidthCommit={(width) => saveSidebarWidth(owner.id, width)}
        onGrouped={(value) => {
          setSidebarGrouped(value);
          saveSidebarGrouping(owner.id, value);
        }}
        onNew={() => {
          leaveCodexLoginForNavigation();
          openNewSandbox();
        }}
        onSettings={() => selectSettings("account")}
        onSelectCreation={selectCreation}
        onSelectSandbox={(item) => openFromSidebar(openSandbox, item, currentRoute.current.route)}
        onSelectTab={selectTab}
        onOpenTab={(item) => {
          leaveCodexLoginForNavigation();
          setOpenIn(item);
        }}
        onLoadMore={(id) => void loadMoreTabs(id)}
        onLoadMoreSessions={() => void loadMoreSessions()}
        canOpenTab={canOpenTab}
        onHideMobile={() => hideMobileNavigation()}
        onNavigate={(target) =>
          hideMobileNavigation(target === "modal" ? "none" : "workspace")
        }
      />
      <main
        ref={workspaceRef}
        className="workspace"
        tabIndex={-1}
        aria-hidden={mobileNavigationOpen || modalOpen || undefined}
        inert={mobileNavigationOpen || modalOpen || undefined}
      >
        <MobileMenuButton
          sessions={sandboxes}
          selectedSandbox={selectedSandbox}
          open={mobileNavigationOpen}
          connectionBadge={connectionBadge}
          disabled={modalOpen}
          buttonRef={mobileMenuButtonRef}
          onOpen={() => setMobileNavigationOpen(true)}
        />
        {settings !== "account" && <ReleaseUpdateNotice onDetails={() => selectSettings("account")} />}
        {codexLoginOpen ? (
          <CodexLoginView
            login={codexLogin}
            onBack={leaveCodexLogin}
            onCancel={() => void cancelCodexConnection(false)}
            onRestart={() => void cancelCodexConnection(true)}
            onResource={(terminal) =>
              setCodexLogin((current) =>
                current
                  ? { ...current, terminal, terminal_id: terminal.id }
                  : current,
              )
            }
          />
        ) : settings ? (
          <Settings
            openSandbox={(item) => openFromResources(openSandbox, item, () => workspaceRef.current?.focus())}
            sessions={sandboxes}
            tabs={tabs}
            workspaceCoordinator={workspaceCoordinator}
            onProfileDirty={onProfileDirty}
            active={settings}
            setActive={selectSettings}
            owner={owner}
            integrations={integrations}
            onChanged={refresh}
            onLogout={onLogout}
            onSecureAccount={onSecureAccount}
            onDisableMFA={onDisableMFA}
            onCodexAction={(action) =>
              void beginCodexConnection(action, "settings")
            }
          />
        ) : questionsSelected ? (
          <QuestionsPage key={route.question ?? "all"} wanted={route.question} sessions={sandboxes} sessionsReady={workspaceAuthoritative} deletion={deletions}
            voice={{ controller: voice, openai: Boolean(integrations.openai) }} onOpen={(item) => {
              const start = performance.now();
              if (openSandbox(item) && opensFeed(item, route)) startFeedOpen(item.id, start, "questions");
            }} />
        ) : sandbox?.incompatibility ? (
          <RetainedSandboxView
            sandbox={sandbox}
            workspace={workspaceCoordinator}
            rename={sessionRename}
            onDelete={() => void deleteSandbox(sandbox)}
          />
        ) : headless && !(showingCreation && creation?.cancelRequested) ? (
          <HeadlessSandboxView
            key={headless.id}
            initial={routeRevision === 0 && route.kind === "sandbox"}
            sandbox={headless}
            workspace={workspaceCoordinator}
            historyId={route.kind === "sandbox" ? route.historyId : undefined}
            onReturnToConversation={() => navigate({ kind: "sandbox", sandboxId: headless.id })}
            onDelete={() => void deleteSandbox(headless)}
            onCancelCreation={() => cancelAcceptedCreation(headless.id)}
            conversationListVersion={latestWorkspace.current?.conversationListVersions?.[headless.id]}
            workspaceGeneration={workspaceSnapshotGeneration.current}
            outboxes={conversationOutboxes.current}
            voice={{ controller: voice, openai: Boolean(integrations.openai), openIntegrations: () => selectSettings("integrations") }}
            rename={sessionRename}
            onRecapChanged={applySessionMetadata}
          />
        ) : showingCreation && creation ? (
          <CreationWorkspace
            creation={creation}
            onOpenResources={() => selectSettings("statistics")}
            session={creationSession}
            terminal={creationTab}
            voice={voiceFor(creationTab)}
            repositories={knownRepositories}
            onResource={updateTab}
            onDisplayReady={() => {
              const current = creationRef.current;
              if (!creationTab || current?.key !== creation.key || current.cancelRequested || createdTabRoute.current?.key === creation.key) return;
              const pending = loadPending(owner.id);
              if (pending?.key === creation.key && pending.cancelRequested) return;
              readyCreations.current.add(creation.key);
              const ready: PendingCreation = { ...current, state: "ready", displayedTerminalId: creationTab.id };
              if (pending?.key === creation.key) publishCreation(ready);
              else setCreation(ready);
              setDisplayedInitialTab({ key: creation.key, sandboxId: creationTab.session_id, terminalId: creationTab.id });
            }}
            onCancel={cancelCreation}
          />
        ) : recoveredCreation && recoveredSession ? (
          <CreationWorkspace
            creation={recoveredCreation}
            onOpenResources={() => selectSettings("statistics")}
            session={recoveredSession}
            terminal={recoveredTab}
            voice={voiceFor(recoveredTab)}
            repositories={knownRepositories}
            onResource={updateTab}
            onDisplayReady={() => {
              const current = recoveredCreationRef.current;
              if (!recoveredTab || current?.key !== recoveredCreation.key || current.cancelRequested) return;
              const ready: PendingCreation = { ...current, state: "ready" };
              recoveredCreationRef.current = ready;
              setRecoveredCreation(ready);
              setDisplayedInitialTab({ key: ready.key, sandboxId: recoveredTab.session_id, terminalId: recoveredTab.id });
            }}
            onCancel={() => {
              const current = recoveredCreationRef.current;
              if (current?.key !== recoveredCreation.key || current.state === "ready") return;
              recoveredCreationRef.current = null;
              publishCreation({ ...current, cancelRequested: true });
              setRecoveredCreation(null);
              setCancelAttempt((value) => value + 1);
            }}
          />
        ) : tab &&
          sandbox?.status !== "failed" &&
          sandbox?.status !== "deleting" &&
          !sandbox?.deletion_phase ? (
          <TabView
            tab={tab}
            sandbox={sandbox}
            workspace={workspaceCoordinator}
            repositories={knownRepositories}
            now={agentNow}
            rename={rename}
            onChanged={updateTab}
            onClose={closeTab}
            voice={voiceFor(tab)}
          />
        ) : routeIsLoading ? (
          <div className="empty-workspace compact">
            {lookupError ? <><p role="alert">{lookupError}</p><Button onClick={() => retryRoute((attempt) => attempt + 1)}>Retry</Button></> :
              <p role="status">{routedTab ? "Loading tab…" : routedSandbox ? "Loading sandbox…" : "Loading workspace…"}</p>}
          </div>
        ) : sandbox && unfinishedCreation ? null : sandbox ? (
          <SandboxView
            sandbox={sandbox}
            tabs={tabs[sandbox.id] ?? []}
            terminalLimit={terminalLimits[sandbox.id] ?? 1}
            latestPIDSample={pidSamples[sandbox.id]}
            metricsFreshUntil={metricsFreshUntil}
            historyRevision={pidHistoryRevision}
            onOpen={() => setOpenIn(sandbox)}
            onDelete={() => void deleteSandbox(sandbox)}
            onSelect={(id) => selectTab(sandbox.id, id)}
          />
        ) : (
          <EmptyWorkspace onCreate={openNewSandbox} />
        )}
      </main>
      <NewSandboxDialog
        ownerID={owner.id}
        opened={newSandbox}
        integrations={integrations}
        retryLaunch={retryLaunch}
        profileID={newSandboxProfile}
        onCancel={() => {
          restoreAfterNewSandboxClose.current = true;
          setRetryLaunch(undefined);
          setNewSandbox(false);
        }}
        onClosed={finishNewSandboxClose}
        onCreate={beginCreate}
        onCodexAction={(action, launch) =>
          void beginCodexConnection(action, "new-sandbox", launch)
        }
        onRepositoryResolved={(repository) =>
          setKnownRepositories((current) => [
            ...current.filter((item) => item.id !== repository.id),
            repository,
          ])
        }
      />
      {openIn && (
        <OpenTabDialog
          sandbox={openIn}
          repository={sandboxRepository(openIn, knownRepositories)}
          integrations={integrations}
          onCodexAction={(action) =>
            void beginCodexConnection(action, { sandbox: openIn })
          }
          onCancel={() => {
            closeModalWithMobileFocus(() => setOpenIn(null));
          }}
          onOpen={async (launch, key) => {
            const revision = currentRoute.current.revision;
            const authGeneration = currentAuthGeneration();
            const action = ++openTabAction.current;
            const sessionID = openIn.id;
            const result = await api.openTerminal(sessionID, key, launch);
            const belongsToCurrentOwner = accessSnapshot().phase === "ready" &&
              currentAuthGeneration() === authGeneration && !sandboxTombstones.current.has(sessionID);
            if (belongsToCurrentOwner && !isWorkspaceTab(result.terminal, sessionID)) throw new Error("Opened tab did not match this sandbox");
            const ownsDialog = openTabAction.current === action;
            if (ownsDialog) setOpenIn(null);
            if (!belongsToCurrentOwner || result.terminal.closed_at || terminalClosedIDs.current.has(result.terminal.id)) return;
            // The stream may publish before it lists this accepted Tab. Keep the row
            // so its mounted terminal and socket survive that publication.
            const paged = pagedTabIDs.current[sessionID] ?? new Set<string>();
            paged.add(result.terminal.id);
            pagedTabIDs.current[sessionID] = paged;
            setTabs((current) => {
              if (terminalClosedIDs.current.has(result.terminal.id)) return current;
              const existing = current[sessionID] ?? [];
              const index = existing.findIndex(
                (item) => item.id === result.terminal.id,
              );
              const next =
                index < 0
                  ? [...existing, result.terminal]
                  : existing.map((item, itemIndex) =>
                      itemIndex === index
                        ? mergeTerminalResource(
                            item,
                            result.terminal,
                            "mutation",
                          )
                        : item,
                    );
              return { ...current, [sessionID]: next };
            });
            if (ownsDialog && isCurrentRoute(revision)) selectTab(sessionID, result.terminal.id);
          }}
        />
      )}
      {retainedDelete && sandboxes.some((item) => item.id === retainedDelete.id) && (
        <Dialog appearance="legacy" trapFocus={!accessSuspended}
          title={deletionQuestion(retainedDelete)}
          onCancel={cancelRetainedDelete}
        >
          <p>
            {retainedDelete.incompatibility ||
            retainedDelete.deletion_error ||
            retainedDelete.deletion_phase
              ? "This deletes the retained sandbox and its services."
              : "This sandbox is unavailable, so unsaved changes cannot be checked. Deleting it stops its work and services."}
          </p>
          <p>{sandboxDeletionNotice}</p>
          <DeletionRepository path={retainedDelete.repository_path} />
          <div className="modal-actions">
            <button
              className="secondary"
              onClick={cancelRetainedDelete}
            >
              Cancel
            </button>
            <button
              className="danger"
              onClick={() => {
                const target = retainedDelete;
                setRetainedDelete(null);
                void deleteSandbox(target, true);
              }}
            >
              Delete sandbox
            </button>
          </div>
        </Dialog>
      )}
      {tabCloseQuestion && tabCloseTarget && <TabCloseDialog key={tabCloseQuestion.operation_id} sandbox={tabCloseTarget} operation={tabCloseQuestion} onAnswer={closeQuestion.answer} onDismiss={closeQuestion.dismiss} />}
      {closeReport && closeTarget && (
        <CloseDialog
          sandbox={closeTarget}
          report={closeReport.report}
          unavailableRequest={closeReport.unavailableRequest}
          onCancel={() => {
            closeModalWithMobileFocus(() => setCloseReport(null));
          }}
          onDelete={async () => {
            setCloseReport(null);
            await deleteSandbox(closeTarget, true);
          }}
        />
      )}
      <VoiceDock controller={voice} blocked={modalOpen || mobileNavigationOpen} concealed={accessSuspended} />
      <div className="workspace-toasts">
        {error && <div className="toast"><ErrorText text={error} /></div>}
        <ThemeStatus />
      </div>
    </AboutSandboxActions.Provider>
    </QuestionsContext.Provider>
    </SectionRecovery.Provider>
  );
}

function RetainedSandboxView({
  sandbox,
  workspace,
  rename,
  onDelete,
}: {
  sandbox: Session;
  workspace?: WorkspaceCoordinator;
  rename: RenameController;
  onDelete: () => void;
}) {
  const retained = sandbox.incompatibility!;
  const deleting =
    sandbox.status === "deleting" || Boolean(sandbox.deletion_phase);
  const title = sandbox.display_title;
  const renamer = canRenameAPISession(sandbox) ? rename : undefined;
  return (
    <div className="sandbox-overview">
      <header className="topbar">
        <div className="retained-session-title">
          <p className="eyebrow">Sandbox</p>
          <SessionTitleMenu id={sandbox.id} title={title} rename={renamer} about={aboutSandbox(sandbox, workspace)}
            deleteAction={close => <DeleteSandboxMenuItem sandbox={sandbox} onDelete={() => { close(); onDelete(); }} />} />
          {sandbox.launch_mode === "headless" && sandbox.title && sandbox.task_description &&
            <p className="session-recap" dir="auto">{sandbox.task_description}</p>}
        </div>
        <div className="top-actions">
          <span className="pill">
            {deleting ? "Deleting…" : "Unavailable after update"}
          </span>
        </div>
      </header>
      <DeletionStatus sandbox={sandbox} />
      {!deleting && (
        <section className="overview-body" role="status">
          <h2>Unavailable after update</h2>
          {retained.stage === "stopped" ? (
            <p>
              This sandbox is incompatible with the current version of Pandbox.
              Containers are stopped and data is preserved. Before deleting, you
              can extract data yourself through Docker.
            </p>
          ) : retained.stage === "blocked" ? (
            <>
              <p>Container stop is not confirmed. Data has not been deleted.</p>
              <p>
                Reason: {retained.blocked_reason || "dependency_unavailable"}
              </p>
              {retained.next_retry_at ? (
                <p>
                  Next attempt:{" "}
                  <DateTime value={retained.next_retry_at} />
                </p>
              ) : null}
            </>
          ) : (
            <p>
              This sandbox is incompatible with the current version of Pandbox.
              Stopping containers; data is not deleted.
            </p>
          )}
        </section>
      )}
    </div>
  );
}

function TabView({
  tab,
  sandbox,
  workspace,
  repositories,
  now,
  rename,
  onChanged,
  onClose,
  voice,
}: {
  tab: TerminalResource;
  sandbox?: Session;
  workspace?: WorkspaceCoordinator;
  repositories: Repository[];
  now: number;
  rename: ReturnType<typeof useTerminalRename>;
  onChanged: (tab: TerminalResource, source?: TerminalUpdateSource) => void;
  onClose: (tab: TerminalResource, key: string, force: boolean) => Promise<void>;
  voice?: TerminalVoice;
}) {
  const [error, setError] = useState("");
  const sessionView = useRef<HTMLDivElement>(null);
  const closeKey = useRef(newIdentity());
  const onRuntimeChanged = useCallback(
    (value: TerminalResource) => onChanged(value, "runtime"),
    [onChanged],
  );
  const close = async (force = false) => {
    if ((force || tab.state !== "ended") && !window.confirm(
      force
        ? "Force close this tab? Processes in this tab will be stopped. If this is the last tab, the server applies your sandbox deletion preference or asks whether to delete the sandbox after closing it."
        : "Close this tab? Processes in this tab will stop. If this is the last tab, the server applies your sandbox deletion preference or asks whether to delete the sandbox after closing it.",
    )) return;
    try {
      await onClose(tab, closeKey.current, force);
    } catch (reason) {
      setError(message(reason));
    }
  };
  const repository =
    isAgentTab(tab) && tab.agent?.repository
      ? tab.agent.repository
      : sandbox
        ? sandboxRepository(sandbox, repositories)
        : "";
  const actionsId = `terminal-actions-${tab.id}`;
  return (
    <div className="session-view terminal-session-view" ref={sessionView}>
      <TerminalHeader
        key={tab.id}
        tab={tab}
        sandbox={sandbox}
        workspace={workspace}
        repository={repository}
        now={now}
        rename={rename}
        closing={tab.state === "stopping"}
        error={error}
        actionsId={tab.state !== "ended" ? actionsId : undefined}
        onClose={() => void close()}
        onForceClose={() => void close(true)}
        onRecapChanged={(value) => onChanged(value, "mutation")}
      />
      <div className="terminal-frame">
        {tab.state !== "ended" ? (
          <Suspense fallback={<p>Attaching terminal…</p>}>
            <Terminal
              key={tab.id}
              terminalId={tab.id}
              resource={tab}
              onResource={onRuntimeChanged}
              ariaLabel={`${tab.title} terminal`}
              actionsTargetId={actionsId}
              preserveFocusWithin={sessionView}
              voice={voice}
            />
          </Suspense>
        ) : (
          <div className="empty-workspace compact">
            <h2>Tab ended</h2>
            <p>{terminalEndReason(tab.end_reason, tab.start_failure_stage)}</p>
            <button onClick={() => void close()}>Close tab</button>
          </div>
        )}
      </div>
    </div>
  );
}

export function SandboxView({
  sandbox,
  tabs,
  terminalLimit,
  latestPIDSample,
  metricsFreshUntil,
  historyRevision = 0,
  onOpen,
  onDelete,
  onSelect,
}: {
  sandbox: Session;
  tabs: TerminalResource[];
  terminalLimit: number;
  latestPIDSample?: PIDSample;
  metricsFreshUntil?: number;
  historyRevision?: number;
  onOpen: () => void;
  onDelete: () => void;
  onSelect: (id: string) => void;
}) {
  const full =
    tabs.filter((tab) => tab.state !== "ended").length >= terminalLimit;
  const [pidHistory, setPIDHistory] = useState<PIDSample[]>([]);
  const [pidHistoryState, setPIDHistoryState] = useState<
    "loading" | "ready" | "unavailable"
  >("loading");
  const [, setPIDClockRevision] = useState(0);
  const pidNow = Date.now();
  const [historyCatchupRevision, setHistoryCatchupRevision] = useState(0);
  const historySandbox = useRef("");
  const latestPIDSampleRef = useRef<PIDSample | undefined>(undefined);
  const historyRevisionRef = useRef(historyRevision);
  useEffect(() => {
    const previous = latestPIDSampleRef.current;
    latestPIDSampleRef.current = latestPIDSample;
    const resyncAlreadyRequestsHistory =
      historyRevisionRef.current !== historyRevision;
    historyRevisionRef.current = historyRevision;
    if (
      !previous ||
      !latestPIDSample ||
      previous.sandbox_id !== latestPIDSample.sandbox_id
    ) {
      return;
    }
    const elapsed =
      Date.parse(latestPIDSample.observed_at) -
      Date.parse(previous.observed_at);
    if (
      latestPIDSample.runtime_incarnation !== previous.runtime_incarnation ||
      elapsed > PID_SAMPLE_GAP_MS
    ) {
      if (!resyncAlreadyRequestsHistory) {
        setHistoryCatchupRevision((value) => value + 1);
      }
    }
  }, [historyRevision, latestPIDSample]);
  useProtectedRead(() => {
    const controller = new AbortController();
    if (historySandbox.current !== sandbox.id) {
      historySandbox.current = sandbox.id;
      latestPIDSampleRef.current = latestPIDSample;
      setPIDHistory([]);
      setPIDHistoryState("loading");
    }
    historyRevisionRef.current = historyRevision;
    void loadPIDHistory(sandbox.id, controller.signal)
      .then((samples) => {
        if (controller.signal.aborted) return;
        setPIDHistory((current) => mergePIDSamples(current, samples));
        setPIDHistoryState("ready");
      })
      .catch(() => {
        if (!controller.signal.aborted) setPIDHistoryState("unavailable");
      });
    return () => controller.abort();
  }, [sandbox.id, historyRevision, historyCatchupRevision]);
  useEffect(() => {
    if (!latestPIDSample) return;
    setPIDHistory((current) => mergePIDSamples(current, [latestPIDSample]));
  }, [latestPIDSample]);
  useEffect(() => {
    const timer = setInterval(
      () => setPIDClockRevision((value) => value + 1),
      5_000,
    );
    return () => clearInterval(timer);
  }, []);
  const currentPIDSample = pidHistory.at(-1);
  const pidAge = currentPIDSample
    ? Math.max(0, pidNow - Date.parse(currentPIDSample.observed_at))
    : 0;
  // The shared metrics deadline confirms quiet counts only while the stream
  // still holds this Sandbox's sample; a retired one ages by its observation.
  const confirmedUntil = latestPIDSample ? metricsFreshUntil : undefined;
  const pidStale = Boolean(
    currentPIDSample &&
      (confirmedUntil !== undefined
        ? performance.now() >= confirmedUntil
        : pidAge > PID_SAMPLE_GAP_MS),
  );
  const chartData = pidChartData(pidHistory, pidNow);
  if (confirmedUntil !== undefined && !pidStale && currentPIDSample)
    chartData.push({
      time: pidNow,
      Processes: currentPIDSample.pids_current,
      Limit: currentPIDSample.pids_unlimited
        ? null
        : (currentPIDSample.pids_max ?? null),
    });
  return (
    <div className="sandbox-overview">
      <header className="topbar">
        <div>
          <p className="eyebrow">Sandbox</p>
          <h1>{sandbox.display_title}</h1>
        </div>
        <div className="top-actions">
          <span className={`pill ${sandbox.status}`}>{sandbox.status}</span>
          <button
            className="secondary"
            disabled={
              sandbox.status !== "ready" ||
              sandbox.ready_for_work === false ||
              full
            }
            onClick={onOpen}
          >
            {full ? "Tab limit reached" : "Open tab"}
          </button>
          <DeleteSandboxButton sandbox={sandbox} onDelete={onDelete} />
        </div>
      </header>
      <section className="overview-body">
        <DeletionStatus sandbox={sandbox} />
        {sandbox.status === "failed" && !sandbox.deletion_phase && (
          <section role="status">
            <h2>Sandbox unavailable</h2>
            <p>
              {sandbox.provisioning?.reason_code === "gitlab_rate_limit_exhausted"
                ? sandbox.provisioning.message
                : sandboxDeletionNotice}
            </p>
          </section>
        )}
        <h2>Tabs</h2>
        <p>
          Tabs in this sandbox share the same files.{" "}
          {tabs.filter((tab) => tab.state !== "ended").length} of{" "}
          {terminalLimit} active.
        </p>
        {tabs.length ? (
          <div className="tab-cards">
            {tabs.map((tab) => (
              <button
                className="tab-card"
                key={tab.id}
                onClick={() => onSelect(tab.id)}
              >
                <strong>{tab.title}</strong>
                <small>{tabState(tab)}</small>
              </button>
            ))}
          </div>
        ) : (
          <p>No open tabs. The sandbox and its files remain available.</p>
        )}
        <SandboxServices sandbox={sandbox} />
        <article className="process-card" aria-label="Sandbox processes">
          <div className="process-heading">
            <div>
              <p className="eyebrow">Processes</p>
              <strong className="process-current">
                {currentPIDSample
                  ? `${currentPIDSample.pids_current} / ${currentPIDSample.pids_unlimited ? "No limit" : currentPIDSample.pids_max}`
                  : "Metrics unavailable"}
              </strong>
            </div>
            <span className={`pill ${pidStale ? "waiting" : "ready"}`}>
              {currentPIDSample
                ? pidStale
                  ? `Stale · ${formatPIDAge(pidAge)}`
                  : `Updated ${formatPIDAge(pidAge)}`
                : pidHistoryState === "loading"
                  ? "Loading history…"
                  : "Unavailable"}
            </span>
          </div>
          <p>
            Includes threads across Tabs and executions in the workspace
            container.
          </p>
          {chartData.length ? (
            <Suspense
              fallback={<div className="process-empty">Loading chart…</div>}
            >
              <ProcessChart
                data={chartData}
                windowStart={pidNow - PID_HISTORY_WINDOW_MS}
                windowEnd={pidNow}
              />
            </Suspense>
          ) : (
            <div className="process-empty">
              {pidHistoryState === "loading"
                ? "Loading the last 3 hours…"
                : "No process samples are available yet."}
            </div>
          )}
          <small>
            Last 3 hours · sampled every 5 seconds. Gaps mean no observation,
            not zero usage.
          </small>
          {currentPIDSample?.pids_events_max ? (
            <small className="warning-text">
              The process limit has been reached{" "}
              {currentPIDSample.pids_events_max} time(s) in this runtime.
            </small>
          ) : null}
          {pidHistoryState === "unavailable" && currentPIDSample ? (
            <small className="warning-text">
              Older history could not be loaded; live measurements remain
              visible.
            </small>
          ) : null}
        </article>
      </section>
    </div>
  );
}

export function mergePIDSamples(current: PIDSample[], incoming: PIDSample[]) {
  const samples = new Map<string, PIDSample>();
  for (const sample of [...current, ...incoming]) {
    if (
      !sample?.runtime_incarnation ||
      !Number.isFinite(Date.parse(sample.observed_at))
    )
      continue;
    samples.set(`${sample.runtime_incarnation}:${sample.observed_at}`, sample);
  }
  return [...samples.values()]
    .sort(
      (left, right) =>
        Date.parse(left.observed_at) - Date.parse(right.observed_at),
    )
    .slice(-2176);
}

const PID_HISTORY_WINDOW_MS = 3 * 60 * 60 * 1_000;
// Allow 15 s of jitter around the Manager's 30 s diagnostic collection cadence.
const PID_SAMPLE_GAP_MS = 45_000;

async function loadPIDHistory(sandboxID: string, signal: AbortSignal) {
  let lastError: unknown;
  for (let attempt = 0; attempt < 3 && !signal.aborted; attempt++) {
    const attemptController = new AbortController();
    const abortAttempt = () => attemptController.abort();
    signal.addEventListener("abort", abortAttempt, { once: true });
    const timeout = window.setTimeout(abortAttempt, 5_000);
    try {
      const response = await api.pidHistory(
        sandboxID,
        attemptController.signal,
      );
      return response.samples ?? [];
    } catch (error) {
      if (isAuthInterruption(error)) throw error;
      lastError = error;
    } finally {
      window.clearTimeout(timeout);
      signal.removeEventListener("abort", abortAttempt);
    }
    if (attempt < 2 && !signal.aborted) {
      await delayWithSignal(500 * (attempt + 1), signal);
    }
  }
  throw lastError ?? new DOMException("Aborted", "AbortError");
}

function delayWithSignal(milliseconds: number, signal: AbortSignal) {
  return new Promise<void>((resolve) => {
    const finish = () => {
      window.clearTimeout(timer);
      signal.removeEventListener("abort", finish);
      resolve();
    };
    const timer = window.setTimeout(finish, milliseconds);
    signal.addEventListener("abort", finish, { once: true });
  });
}

export function pidChartData(samples: PIDSample[], now?: number) {
  const result: Array<{
    time: number;
    Processes: number | null;
    Limit: number | null;
  }> = [];
  let previous: PIDSample | undefined;
  const visible =
    now === undefined
      ? samples
      : samples.filter((sample) => {
          const observed = Date.parse(sample.observed_at);
          return observed >= now - PID_HISTORY_WINDOW_MS && observed <= now;
        });
  for (const sample of visible) {
    const observed = Date.parse(sample.observed_at);
    if (
      previous &&
      (sample.runtime_incarnation !== previous.runtime_incarnation ||
        observed - Date.parse(previous.observed_at) > PID_SAMPLE_GAP_MS)
    ) {
      result.push({
        time: (observed + Date.parse(previous.observed_at)) / 2,
        Processes: null,
        Limit: null,
      });
    }
    result.push({
      time: observed,
      Processes: sample.pids_current,
      Limit: sample.pids_unlimited ? null : (sample.pids_max ?? null),
    });
    previous = sample;
  }
  return result;
}

function formatPIDAge(milliseconds: number) {
  if (milliseconds < 1_000) return "just now";
  if (milliseconds < 60_000) return `${Math.floor(milliseconds / 1_000)}s ago`;
  return `${Math.floor(milliseconds / 60_000)}m ago`;
}

function OpenTabDialog({
  sandbox,
  repository,
  integrations,
  onCodexAction,
  onCancel,
  onOpen,
}: {
  sandbox: Session;
  repository: string;
  integrations: IntegrationStatus;
  onCodexAction: (action: Exclude<CodexConnectionAction, null>) => void;
  onCancel: () => void;
  onOpen: (launch: TerminalLaunch, key: string) => Promise<void>;
}) {
  const accessReady = useAccess().phase === "ready";
  const defaultAgent = AGENT_KINDS[0];
  const defaultInstalled = sandbox.tools?.some(tool => tool.name === defaultAgent) ?? false;
  const [preset, setPreset] = useState<Preset>(defaultInstalled ? defaultAgent : "terminal");
  const [submitting, setSubmitting] = useState(false);
  const [error, setError] = useState("");
  const codexConnection = useCodexConnection(integrations.codex_connection);
  const operation = useRef<{ key: string; launch: TerminalLaunch } | null>(
    null,
  );
  const [ambiguous, setAmbiguous] = useState(false);
  const openBlocked = submitting ||
    (!operation.current && isAgentKind(preset) && !canLaunchAgent(integrations, preset));
  useEffect(() => {
    diagnoseConnection("action_blocked", {
      ...connectionConfirmation(integrations.codex_connection),
      endpoint_category:
        preset === "codex" ? "codex_launch" : "terminal_launch",
      sandbox_id: sandbox.id,
      state: codexConnection.state,
      blocked_reason: submitting
        ? "submitting"
        : openBlocked && preset === "codex"
          ? "codex_unavailable"
          : "none",
      outcome: openBlocked ? "disabled" : "enabled",
    });
  }, [
    preset,
    submitting,
    openBlocked,
    codexConnection.canLaunch,
    codexConnection.state,
    integrations.codex_connection,
    sandbox.id,
  ]);
  const title = initialTabTitle(preset, repository);
  return (
    <Dialog appearance="legacy" trapFocus={accessReady} title="Open tab" onCancel={onCancel} busy={submitting}>
      <p>Tabs in this sandbox share the same files.</p>
      <form
        onSubmit={async (event) => {
          event.preventDefault();
          diagnoseConnection("action_request", {
            ...connectionConfirmation(integrations.codex_connection),
            endpoint_category:
              preset === "codex" ? "codex_launch" : "terminal_launch",
            sandbox_id: sandbox.id,
            outcome: openBlocked ? "blocked" : "clicked",
          });
          if (openBlocked) return;
          setSubmitting(true);
          operation.current ??= {
            key: newIdentity(),
            launch: terminalPreset(preset, title),
          };
          const submitted = operation.current;
          try {
            await onOpen(submitted.launch, submitted.key);
          } catch (reason) {
            setError(message(reason));
            // Only public errors that prove rejection before acceptance may
            // release the frozen operation. Infrastructure/proxy responses
            // and transport failures retry the exact key and payload.
            if (terminalOpenRejectedBeforeAcceptance(reason)) {
              operation.current = null;
              setAmbiguous(false);
            } else {
              setPreset(submitted.launch.launch_kind ?? "terminal");
              setAmbiguous(true);
            }
            setSubmitting(false);
          }
        }}
      >
        <LaunchPicker
          value={preset}
          available={Object.fromEntries(AGENT_KINDS.map(kind => [kind, canLaunchAgent(integrations, kind)]))}
          selectable={Object.fromEntries(AGENT_KINDS.map(kind => [kind, sandbox.tools?.some(tool => tool.name === kind) ?? false]))}
          disabled={ambiguous}
          onChange={(value) => {
            setPreset(value);
            setError("");
          }}
        />
        {preset === "codex" && !codexConnection.canLaunch ? (
          <div className="connection-guidance">
            <p>{codexConnection.message}</p>
            {codexConnection.action ? (
              <button
                type="button"
                onClick={() => onCodexAction(codexConnection.action!)}
              >
                {codexConnection.action === "reconnect"
                  ? "Reconnect Codex"
                  : codexConnection.action === "connect"
                    ? "Connect Codex"
                    : codexConnection.action === "resume"
                      ? "Continue sign-in"
                      : "Check connection"}
              </button>
            ) : null}
          </div>
        ) : null}
        {error && <ErrorText text={error} />}
        <div className="dialog-actions">
          <button
            type="button"
            className="secondary"
            disabled={submitting}
            onClick={onCancel}
          >
            Cancel
          </button>
          <button disabled={openBlocked}>
            {submitting
              ? "Opening…"
              : ambiguous
                ? `Retry Open ${title}`
                : `Open ${title}`}
          </button>
        </div>
      </form>
    </Dialog>
  );
}

function tabState(tab: TerminalResource) {
  return tab.state === "running"
    ? "Open"
    : tab.state === "stopping"
      ? "Closing"
      : tab.state.charAt(0).toUpperCase() + tab.state.slice(1);
}
function terminalEndReason(reason?: string, startFailureStage?: string) {
  if (reason === "start_failed" && startFailureStage === "manager_restart") {
    return "The Manager restarted before this tab opened. Open a new tab to try again.";
  }
  const message = reason === "user_terminated"
    ? "The tab was closed."
    : reason === "runtime_lost"
      ? "The sandbox runtime was lost."
      : reason || "The process exited.";
  return startFailureStage ? `${message} (${startFailureStage})` : message;
}
function EmptyWorkspace({ onCreate }: { onCreate: () => void }) {
  return (
    <div className="empty-workspace">
      <div className="workspace-welcome">
        <span className="brand-mark" aria-hidden="true" />
        <div>
          <h1>Your workspace is ready</h1>
          <p>Create a sandbox to start an agent or open a terminal.</p>
        </div>
        <Button onClick={onCreate}>Create first sandbox</Button>
      </div>
    </div>
  );
}

function CodexLoginView({
  login,
  onBack,
  onCancel,
  onRestart,
  onResource,
}: {
  login: CodexLogin | null;
  onBack: () => void;
  onCancel: () => void;
  onRestart: () => void;
  onResource: (terminal: TerminalResource) => void;
}) {
  const canceling =
    login?.status === "canceling" || login?.status === "cleanup_pending";
  const preparing = !login?.terminal && (!login || isActiveCodexLogin(login));
  return (
    <div className="session-view codex-login-view">
      <header className="topbar">
        <div className="tab-heading">
          <p className="eyebrow">Integrations</p>
          <h1>Connect Codex</h1>
          <div className="topbar-agent">
            <span
              className={`status-dot ${login?.terminal?.state ?? "starting"}`}
              role="img"
              aria-label={
                canceling
                  ? "Canceling sign-in"
                  : preparing
                    ? "Preparing sign-in"
                    : "Codex sign-in terminal"
              }
            />
            <span>
              {canceling
                ? "Canceling…"
                : login?.stage === "checking_connection"
                  ? "Checking connection…"
                  : preparing
                    ? "Preparing sign-in terminal…"
                    : "Complete sign-in in the terminal"}
            </span>
          </div>
        </div>
        <div className="top-actions">
          <button className="secondary" onClick={onBack}>
            Back to integrations
          </button>
          {login && isActiveCodexLogin(login) ? (
            <button className="danger" disabled={canceling} onClick={onCancel}>
              {canceling ? "Canceling…" : "Cancel sign-in"}
            </button>
          ) : null}
        </div>
      </header>
      {login?.error ? <ErrorText text={login.error} /> : null}
      <div className="terminal-frame">
        {login?.restart_required ? (
          <div className="empty-workspace compact" aria-live="polite">
            <h2>Restart sign-in to use the secure terminal</h2>
            <p>
              This sign-in began before interactive login terminals were
              available. Pandbox will finish canceling it before starting a new
              sign-in.
            </p>
            <button disabled={canceling} onClick={onRestart}>
              {canceling ? "Restarting…" : "Restart sign-in"}
            </button>
          </div>
        ) : login?.terminal && login.terminal.state !== "ended" ? (
          <Suspense fallback={<p>Attaching terminal…</p>}>
            <Terminal
              key={login.terminal.id}
              terminalId={login.terminal.id}
              resource={login.terminal}
              onResource={onResource}
              ariaLabel="Codex sign-in terminal"
              allowImages={false}
            />
          </Suspense>
        ) : (
          <div className="empty-workspace compact" aria-live="polite">
            <h2>
              {canceling
                ? "Canceling sign-in…"
                : login?.stage === "checking_connection"
                  ? "Checking connection…"
                  : "Preparing secure terminal…"}
            </h2>
            <p>
              {canceling
                ? "Cleanup is still in progress. You can safely return to Settings."
                : "The login process will continue if you leave this screen."}
            </p>
          </div>
        )}
      </div>
    </div>
  );
}

function Settings({
  openSandbox,
  sessions,
  tabs,
  workspaceCoordinator,
  onProfileDirty,
  active,
  setActive,
  owner,
  integrations,
  onChanged,
  onLogout,
  onSecureAccount,
  onDisableMFA,
  onCodexAction,
}: {
  openSandbox: (session: Session) => boolean;
  sessions: Session[];
  tabs: Record<string, TerminalResource[]>;
  workspaceCoordinator?: WorkspaceCoordinator;
  onProfileDirty: (dirty: boolean) => void;
  active: SettingsTab;
  setActive: (value: SettingsTab) => boolean;
  owner: Owner;
  integrations: IntegrationStatus;
  onChanged: () => Promise<void>;
  onLogout: () => void;
  onSecureAccount: () => void;
  onDisableMFA: () => void;
  onCodexAction: (action: Exclude<CodexConnectionAction, null>) => void;
}) {
  useLayoutEffect(() => {
    document.scrollingElement?.scrollTo(0, 0);
  }, [active]);

  const onTabKeyDown = (event: KeyboardEvent<HTMLDivElement>) => {
    let index = settingsTabs.findIndex(({ id }) => id === active);
    switch (event.key) {
      case "ArrowLeft": index--; break;
      case "ArrowRight": index++; break;
      case "Home": index = 0; break;
      case "End": index = settingsTabs.length - 1; break;
      default: return;
    }
    event.preventDefault();
    const next = settingsTabs[(index + settingsTabs.length) % settingsTabs.length].id;
    if (setActive(next)) {
      event.currentTarget.querySelector<HTMLButtonElement>(`#settings-tab-${next}`)?.focus();
    }
  };

  return (
    <div className="settings-layout" data-active-tab={active}>
      <header className="settings-title"><h1>Settings</h1></header>
      <div className="settings-tab-bar">
        <div className="settings-tabs" role="tablist" aria-label="Settings" onKeyDown={onTabKeyDown}>
          {settingsTabs.map(({ id, label }) => {
            const warning = id === "account" && !owner.mfa_enabled;
            return (
              <Button
                type="button"
                variant="secondary"
                role="tab"
                id={`settings-tab-${id}`}
                key={id}
                aria-label={warning ? label : undefined}
                aria-describedby={warning ? "settings-account-warning" : undefined}
                aria-selected={id === active}
                aria-controls="settings-panel"
                tabIndex={id === active ? 0 : -1}
                onClick={event => {
                  if (!setActive(id)) {
                    event.currentTarget.parentElement
                      ?.querySelector<HTMLButtonElement>(`#settings-tab-${active}`)?.focus();
                  }
                }}
              >
                {label}
                {warning && (
                  <>
                    <SecurityWarningIcon label={accountMFAWarning} />
                    <span id="settings-account-warning" hidden>{accountMFAWarning}</span>
                  </>
                )}
              </Button>
            );
          })}
        </div>
      </div>
      <div className="settings-body">
        <section className="settings-content" id="settings-panel" role="tabpanel" aria-labelledby={`settings-tab-${active}`} tabIndex={active === "statistics" ? 0 : undefined}>
          {active === "integrations" ? (
            <>
              <div className="settings-integration-section">
                <IntegrationsPanel status={integrations} onChanged={onChanged} onCodexAction={onCodexAction} />
              </div>
              <div className="settings-integration-section"><APIConnectionsPanel /></div>
              <div className="settings-integration-section"><APIAccessPanel /></div>
            </>
          ) : active === "profiles" ? (
            <ProfilesPanel onDirtyChange={onProfileDirty} />
          ) : active === "statistics" ? (
            <Suspense fallback={<p role="status">Loading resources…</p>}>
              <ResourcesTab navigation={{ open: openSandbox }} sessions={sessions} tabs={tabs} workspace={workspaceCoordinator} />
            </Suspense>
          ) : (
            <AccountPanel
              owner={owner}
              onLogout={onLogout}
              onSecureAccount={onSecureAccount}
              onDisableMFA={onDisableMFA}
            />
          )}
        </section>
      </div>
    </div>
  );
}
function AccountPanel({
  owner,
  onLogout,
  onSecureAccount,
  onDisableMFA,
}: {
  owner: Owner;
  onLogout: () => void;
  onSecureAccount: () => void;
  onDisableMFA: () => void;
}) {
  const { regenerateRecoveryCodes, mfaOperationBusy, mfaOperationError } =
    useAuthControls();
  const [securityOpen, setSecurityOpen] = useState(mfaOperationBusy || Boolean(mfaOperationError));
  useEffect(() => {
    if (mfaOperationError) setSecurityOpen(true);
  }, [mfaOperationError]);
  const [deleteOnLastTab, setDeleteOnLastTab] = useState(false);
  const [closePreferenceError, setClosePreferenceError] = useState("");
  const [closePreferenceBusy, setClosePreferenceBusy] = useState(true);
  const [closePreferenceFeedback, setClosePreferenceFeedback] = useState("");
  useEffect(() => {
    let active = true;
    api.closePreferences().then(result => { if(active) setDeleteOnLastTab(Boolean(result.delete_sandbox_on_last_tab)) })
      .catch(reason => { if(active) setClosePreferenceError(message(reason)) })
      .finally(() => { if(active) setClosePreferenceBusy(false) });
    return () => { active=false };
  }, []);
  const saveClosePreference = async (enabled: boolean) => {
    setClosePreferenceBusy(true);
    setClosePreferenceError("");
    setClosePreferenceFeedback("Saving…");
    setDeleteOnLastTab(enabled);
    try {
      const saved = await api.saveClosePreferences(enabled);
      setDeleteOnLastTab(saved.delete_sandbox_on_last_tab);
      setClosePreferenceFeedback("Saved");
    } catch (reason) {
      setDeleteOnLastTab(!enabled);
      setClosePreferenceError(message(reason));
      setClosePreferenceFeedback("");
    } finally {
      setClosePreferenceBusy(false);
    }
  };

  const mfa = owner.mfa;
  return (
    <div className="account-panel">
      <header className="account-identity">
        <OwnerAvatar />
        <div><h2>{owner.username}</h2><p>Instance owner</p></div>
      </header>
      <ReleaseUpdateSettings />
      <section aria-labelledby="account-security-title">
        <h3 id="account-security-title">Security</h3>
        <SettingsGroup>
          {owner.mfa_enabled ? (
            <Disclosure
              className="account-mfa"
              open={securityOpen}
              onToggle={event => setSecurityOpen(event.currentTarget.open)}
              summary={
                <SettingsRow
                  as="summary"
                  label="Two-factor authentication"
                  hint="Authenticator app"
                  aria-label="Manage two-factor authentication"
                  aria-describedby="account-mfa-status"
                >
                  <span className="account-row-actions">
                    <span className="account-state" id="account-mfa-status" data-enabled>
                      {mfaOperationBusy ? "Generating codes…" : "Enabled"}
                    </span>
                    <DisclosureIndicator>Manage</DisclosureIndicator>
                  </span>
                </SettingsRow>
              }
            >
              <div className="account-security-details">
                <dl className="account-security-values">
                  <div>
                    <dt>Connected on</dt>
                    <dd>{mfa?.enabled_at ? <DateTime value={mfa.enabled_at} /> : "Unavailable"}</dd>
                  </div>
                  <div>
                    <dt>Recovery codes</dt>
                    <dd>
                      {mfa ? `${mfa.recovery_codes_remaining} remaining` : "Unavailable"}
                      {mfa?.recovery_codes_generated_at && <small>Generated <DateTime value={mfa.recovery_codes_generated_at} /></small>}
                    </dd>
                  </div>
                  <div>
                    <dt>Last used</dt>
                    <dd>{mfa?.last_used_at ? <DateTime value={mfa.last_used_at} /> : "Unavailable"}</dd>
                  </div>
                </dl>
                <div className="account-security-actions">
                  <Button appearance="compact" variant="secondary" disabled={mfaOperationBusy} onClick={onSecureAccount}>
                    Reconfigure authenticator
                  </Button>
                  <Button appearance="compact" variant="secondary" disabled={mfaOperationBusy} onClick={regenerateRecoveryCodes}>
                    {mfaOperationBusy ? "Generating…" : "Generate new recovery codes"}
                  </Button>
                  <Button appearance="compact" variant="danger" disabled={mfaOperationBusy} onClick={onDisableMFA}>
                    Disable two-factor authentication
                  </Button>
                </div>
                {mfaOperationError && <ErrorText text={mfaOperationError} />}
              </div>
            </Disclosure>
          ) : (
            <SettingsRow label="Two-factor authentication" hint="Use an authenticator app to secure sign-in.">
              <div className="account-row-actions">
                <span className="account-state">Not enabled</span>
                <Button appearance="compact" variant="secondary" aria-label="Set up two-factor authentication" onClick={onSecureAccount}>Set up</Button>
              </div>
            </SettingsRow>
          )}
        </SettingsGroup>
      </section>
      <AppearanceSettings />
      <TimeZoneSettings />
      <RecapDefaultsSettings />
      <GitIdentitySettings />
      <section aria-labelledby="account-preferences-title">
        <h3 id="account-preferences-title">Sandbox preferences</h3>
        <SettingsGroup>
          <SettingsRow
            label="Delete sandbox when its last tab closes"
            labelFor="account-close-on-last-tab"
            labelID="account-close-label"
            hint="Deletes without asking and stops active work. Applies to every client."
            hintID="account-close-description"
            detail={<span className="account-feedback" role="status" data-saved={closePreferenceFeedback === "Saved" || undefined}>{closePreferenceFeedback}</span>}
          >
            <Switch
              id="account-close-on-last-tab"
              aria-labelledby="account-close-label"
              aria-describedby={closePreferenceError ? "account-close-description account-close-error" : "account-close-description"}
              checked={deleteOnLastTab}
              disabled={closePreferenceBusy}
              onChange={event => void saveClosePreference(event.currentTarget.checked)}
            />
          </SettingsRow>
          {closePreferenceError && <p id="account-close-error" className="account-preference-error" role="alert">{closePreferenceError}</p>}
        </SettingsGroup>
      </section>
      <section className="account-retention" aria-labelledby="account-retention-title">
        <h3 id="account-retention-title">Storage &amp; retention</h3>
        <SettingsGroup>
          <ExecutionOutputStorage />
          <ConversationHistoryStorage />
        </SettingsGroup>
      </section>
      <Button appearance="compact" variant="danger" className="account-signout-button" onClick={onLogout}>Sign out</Button>
    </div>
  );
}
function CloseDialog({
  sandbox,
  report,
  unavailableRequest,
  onCancel,
  onDelete,
}: {
  sandbox: Session;
  report?: CloseCheck;
  unavailableRequest?: string;
  onCancel: () => void;
  onDelete: () => Promise<void>;
}) {
  const accessReady = useAccess().phase === "ready";
  const files = [
    ...(report?.modified_files ?? []),
    ...(report?.untracked_files ?? []),
    ...(report?.ignored_files ?? []),
  ];
  return (
    <Dialog appearance="legacy" className="deletion-dialog" size="48rem" trapFocus={accessReady} title={deletionQuestion(sandbox)} onCancel={onCancel}>
      {!report && (
        <p>
          Unsaved work cannot be checked because the sandbox could not be
          inspected.
        </p>
      )}
      <p>
        {sandboxDeletionNotice}
      </p>
      {unavailableRequest && <p>Diagnostic reference: {unavailableRequest}</p>}
      <DeletionEntries repository={sandbox.repository_path} count={`Files and folders: ${files.length}`}
        entries={files.map((value, index) => ({ key: `file-${index}`, content: <code>{value}</code> }))} />
      <p>
        {report?.active_terminal ? "Open Tabs will stop. " : ""}
        {report?.active_executions
          ? `${report.active_executions} background tasks will stop.`
          : ""}
      </p>
      <div className="dialog-actions">
        <button className="secondary" onClick={onCancel}>
          Keep sandbox
        </button>
        <button className="danger" onClick={() => void onDelete()}>
          Delete sandbox
        </button>
      </div>
    </Dialog>
  );
}
function SecurityWarningIcon({ label }: { label: string }) {
  return (
    <IconAlertCircleFilled
      className="security-warning"
      role="img"
      aria-label={label}
    />
  );
}
function sandboxRepository(session: Session, repositories: Repository[]) {
  return session.repository_id
    ? (repositories.find((value) => String(value.id) === session.repository_id)
        ?.path_with_namespace ?? "")
    : "";
}
function sidebarGroupingKey(ownerID: string) {
  return `pandbox.sidebar.${location.origin}.${ownerID}.grouped`;
}
function loadSidebarGrouping(ownerID: string) {
  try {
    return localStorage.getItem(sidebarGroupingKey(ownerID)) === "true";
  } catch {
    return false;
  }
}
function saveSidebarGrouping(ownerID: string, grouped: boolean) {
  try {
    localStorage.setItem(sidebarGroupingKey(ownerID), String(grouped));
  } catch {
    /* optional preference */
  }
}
function sidebarWidthKey(ownerID: string) {
  return `pandbox.sidebar.${location.origin}.${ownerID}.width`;
}
function loadSidebarWidth(ownerID: string) {
  try {
    const text = localStorage.getItem(sidebarWidthKey(ownerID))?.trim();
    if (text) {
      const width = Number(text);
      if (Number.isFinite(width)) return clampSidebarWidth(width);
    }
  } catch {
    /* optional preference */
  }
  return 272;
}
function saveSidebarWidth(ownerID: string, width: number) {
  try {
    localStorage.setItem(sidebarWidthKey(ownerID), String(width));
  } catch {
    /* optional preference */
  }
}
function message(reason: unknown) {
  return resourceError(reason);
}
