import { useAPIConnectionList } from "../api-connections/useAPIConnectionList";
import { AGENTS, isAgentKind, canLaunchAgent, type AgentKind } from "../../agents";
import { Button } from "../../ui/Button";
import { useAccess, useProtectedRead } from '../auth/useProtectedRead';
import { isAuthInterruption } from '../auth/authOutcome';
import {
  connectionConfirmation,
  diagnoseConnection,
} from "../../connectionDiagnostics";
import { useEffect, useId, useLayoutEffect, useMemo, useRef, useState, type CSSProperties } from "react";
import { FocusTrap, Portal } from "@mantine/core";
import {api} from "../../api";
import type {
  AgentSelection,
  IntegrationStatus,
  MessengerMode,
  Repository,
  RepositorySource,
  ToolCatalog,
  EnvironmentProfile,
} from "../../api";
import { RepositoryPicker } from "./RepositoryPicker";
import { anySourceConnected, incompleteSourcesText, repositorySourceName, sourceConnected } from "./RepositorySource";
import { EnvironmentSelect, useProfileEditor } from "./EnvironmentProfiles";
import { startEditor } from "./ProfileEditor";
import { ProfileDialog } from "./ProfileDialog";
import { AgentSettings } from "./AgentSettings";
import { SettingSelect } from "./SettingSelect";
import { useAPIAgentSelection, type ParticipantSelection } from "./useAPIAgentSelection";
import { useEnvironmentProfiles } from "./useEnvironmentProfiles";
import { FullAccessConfirmation } from "./FullAccessConfirmation";
import { messengerOptions } from "../messenger/messenger";
import {
  useCodexConnection,
  type CodexConnectionAction,
} from "../auth/codexConnection";
import {
  acknowledgeWarning,
  loadDraft,
  saveDraft,
  warningAcknowledged,
  type SandboxDraft,
} from "./preferences";
import "./design.css";
export type SandboxSubmission = { draft: SandboxDraft; headless?: AgentSelection; peer?: AgentSelection; classic?: AgentSelection; messenger?: MessengerMode; askQuestions?: boolean };
export type SandboxLaunchSelection = { mode: "headless" | "classic"; agent?: AgentSelection; peer?: AgentSelection; messenger?: MessengerMode; askQuestions?: boolean };

type OpenAs = "chat" | "terminal" | "shell";
const openAsOptions = [
  {value: "chat", label: "Chat", description: "Talk to the agent here"},
  {value: "terminal", label: "Agent in terminal", description: "The agent's own command-line interface"},
  {value: "shell", label: "Shell only", description: "No agent"},
] as const;
const permissionOptions = [
  {value: "ask", label: "Ask for approval", description: "The agent asks when needed"},
  {value: "full", label: "Full access", description: "Run commands and edit files without approval"},
] as const;
const askQuestionsOptions = [{value: "off", label: "Off"}, {value: "on", label: "On"}] as const;

export function NewSandboxDialog({
  ownerID,
  opened,
  integrations,
  retryLaunch,
  profileID: requestedProfile,
  onCancel,
  onClosed,
  onCreate,
  onRepositoryResolved,
  onCodexAction,
}: {
  ownerID: string;
  opened: boolean;
  integrations: IntegrationStatus;
  retryLaunch?: SandboxLaunchSelection;
  /** Open with this profile selected instead of the draft's. */
  profileID?: string;
  catalog?: ToolCatalog[];
  onCancel: () => void;
  onClosed?: () => void;
  onCreate: (submission: SandboxSubmission) => void;
  onRepositoryResolved?: (repository: Repository) => void;
  onCodexAction?: (action: Exclude<CodexConnectionAction, null>, launch?: SandboxLaunchSelection) => void;
}) {
  const preparationStatusID = useId();
  const suspended = useAccess().phase !== 'ready';
  const initial = useRef(loadDraft(ownerID));
  const defaults = initial.current;
  const connection = useCodexConnection(integrations.codex_connection);
  const [recentRepositories,setRecentRepositories] = useState<Repository[]>([]);
  const [recentError,setRecentError] = useState(false);
  const [recentIncomplete,setRecentIncomplete] = useState<RepositorySource[]>([]);
  const [selectedRepository,setSelectedRepository] = useState<Repository>();
  useProtectedRead(()=>{
    if (!opened) return;
    const controller = new AbortController();
    const timer = window.setTimeout(()=>controller.abort(),20_000);
    setRecentError(false);
    void api.recentRepositories(controller.signal).then(result=>{if (!controller.signal.aborted) {setRecentRepositories(result.repositories);setRecentIncomplete(result.incomplete_sources ?? []);}}).catch(reason=>{if (!controller.signal.aborted && !isAuthInterruption(reason)) setRecentError(true);}).finally(()=>window.clearTimeout(timer));
    return ()=>{controller.abort();window.clearTimeout(timer);};
  },[opened,ownerID]);
  const [repositoryQuery, setRepositoryQuery] = useState("");
  const [repository, setRepository] = useState(defaults?.repository ?? "");
  const [validation, setValidation] = useState({
    id: defaults?.repository ?? "",
    valid: !defaults?.repository,
  });
  const [openAs, setOpenAs] = useState<OpenAs>("chat");
  const [preferredKind, setPreferredKind] = useState<AgentKind>();
  // Every new sandbox starts with one agent; only a returned attempt restores its peer.
  const [peerAdded, setPeerAdded] = useState(false);
  // The agent the owner gave full access in its terminal. Never restored: a
  // chat always has it, so a saved draft says nothing about a terminal.
  const [fullAccessKind, setFullAccessKind] = useState<AgentKind>();
  // Unset until the owner picks one: the last create's position is the default.
  const [messengerChoice, setMessengerChoice] = useState<MessengerMode>();
  const [askQuestionsChoice, setAskQuestionsChoice] = useState<boolean>();
  const warningRevision = 1;
  const [confirming, setConfirming] = useState<AgentKind | null>(null),
    [remember, setRemember] = useState(false);
  const [selected, setSelected] = useState<EnvironmentProfile | null>(null),
    [selectedID, setSelectedID] = useState(defaults?.profile?.id ?? "default");
  const [saving, setSaving] = useState(false);
  const title = useRef<HTMLHeadingElement>(null);
  const opener = useRef<HTMLElement | null>(null);
  const wasOpened = useRef(false);
  if (
    opened &&
    !wasOpened.current &&
    document.activeElement instanceof HTMLElement
  )
    opener.current = document.activeElement;
  wasOpened.current = opened;
  const closeCallback = useRef(onClosed);
  closeCallback.current = onClosed;
  const select = (profile: EnvironmentProfile | null) => {
    setSelected(profile);
    if (profile) setSelectedID(profile.id);
  };
  const connectionList = useAPIConnectionList(opened);
  const data = useEnvironmentProfiles(opened, selectedID, select);
  const { editor, setEditor, restoreFocus, listActions } = useProfileEditor(data.selected);
  // The pinned footer covers the end of the scroll area. Its height, kept as
  // scroll padding, keeps a focused control above it.
  const [footer, setFooter] = useState<HTMLElement | null>(null);
  const [footerHeight, setFooterHeight] = useState(0);
  useLayoutEffect(() => {
    if (!footer) return;
    const measure = () => setFooterHeight(footer.getBoundingClientRect().height);
    measure();
    if (typeof ResizeObserver === "undefined") return;
    const observer = new ResizeObserver(measure);
    observer.observe(footer, { box: "border-box" });
    return () => observer.disconnect();
  }, [footer]);
  useEffect(() => {
    if (!opened) return;
    const draft = loadDraft(ownerID);
    const profileID = requestedProfile ?? draft?.profile?.id ?? "default";
    setRepository(draft?.repository ?? "");
    setRepositoryQuery("");
    setSelectedID(profileID);
    setPreferredKind(isAgentKind(draft?.launch) ? draft.launch : undefined);
    setOpenAs(retryLaunch?.mode === "classic" ? "terminal" : "chat");
    setPeerAdded(retryLaunch?.mode === "headless" && Boolean(retryLaunch.peer));
    setFullAccessKind(undefined);
    setMessengerChoice(retryLaunch?.messenger);
    setAskQuestionsChoice(retryLaunch?.askQuestions);
    setConfirming(null);
    setRemember(false);
    setEditor(null);
  }, [opened, ownerID, retryLaunch, requestedProfile]);
  useEffect(() => {
    if (opened) {
      if (!suspended && !confirming && !editor) title.current?.focus({ preventScroll: true });
      const old = document.body.style.overflow;
      document.body.style.overflow = "hidden";
      return () => {
        document.body.style.overflow = old;
      };
    }
    closeCallback.current?.();
    const focus = opener.current;
    if (
      window.innerWidth > 760 &&
      focus?.isConnected &&
      !focus.closest("[inert]")
    )
      focus.focus({ preventScroll: true });
  }, [opened, suspended]);
  const withAgent = openAs !== "shell";
  const apiAgent = useAPIAgentSelection({ opened, enabled: opened && !suspended, ownerID, preferredKind, integrations,
    profile: selected, retrySelection: retryLaunch?.agent, retryPeer: retryLaunch?.peer });
  const agent = withAgent ? apiAgent.kind : undefined;
  const selection = withAgent ? apiAgent.selection : undefined;
  // Two agents need a conversation: a terminal runs one.
  const pair = openAs === "chat" && peerAdded;
  const peerSelection = pair ? apiAgent.peer.selection : undefined;
  const kinds = [agent, pair ? apiAgent.peer.kind : undefined];
  const codexGuidance = withAgent && (kinds.includes("codex") || (!agent && selected?.definition.tools.some(tool => tool.id === "codex")));
  const claudeGuidance = withAgent && !canLaunchAgent(integrations, "claude") &&
    (kinds.includes("claude") || (!agent && selected?.definition.tools.some(tool => tool.id === "claude")));
  const fullAccess = openAs === "terminal" && agent !== undefined && fullAccessKind === agent;
  // This project needs a repository: without one the position is Off, never widened to All.
  const wantedMessenger = messengerChoice ?? apiAgent.lastMessenger ?? "off";
  const messenger = wantedMessenger === "project" && !repository ? "off" : wantedMessenger;
  const askQuestions = askQuestionsChoice ?? apiAgent.lastAskQuestions;
  // The button that adds or removes the peer disappears, so focus moves on.
  const addPeerButton = useRef<HTMLButtonElement>(null);
  const peerModel = useRef<HTMLButtonElement>(null);
  const movePeerFocus = useRef(false);
  const choosePeer = (added: boolean) => {
    movePeerFocus.current = true;
    setPeerAdded(added);
  };
  useLayoutEffect(() => {
    if (!movePeerFocus.current) return;
    movePeerFocus.current = false;
    (peerAdded ? peerModel : addPeerButton).current?.focus();
  }, [peerAdded]);
  const chooseModel = (participant: ParticipantSelection, value: string) => {
    const kind = participant.chooseModel(value);
    if (kind && kind !== participant.kind) setFullAccessKind(undefined);
  };
  const preference = useMemo<SandboxDraft>(
    () => ({
      repository,
      launch: withAgent ? agent ?? "codex" : "terminal",
      profile: selected
        ? { id: selected.id, revision: selected.revision }
        : (defaults?.profile ?? { id: "default", revision: 1 }),
      agentFullAccess: fullAccess,
    }),
    [repository, withAgent, agent, selected, fullAccess],
  );
  const repositoryValid =
    (!repositoryQuery.trim() && !repository) ||
    (Boolean(repository) && validation.id === repository && validation.valid);
  const invalid =
    !repositoryValid ||
    !selected ||
    selected.status !== "ready" ||
    !selected.ready ||
    (withAgent && !selection) ||
    (pair && !peerSelection) ||
    (selected.admission
      ? selected.admission.state !== "admitted"
      : selected.ready.environment_fingerprint !== selected.desired?.environment_fingerprint);

  const blockedReason = !repositoryValid
    ? "repository_invalid"
    : !selected
      ? "profile_missing"
      : selected.status !== "ready" || !selected.ready
        ? "profile_not_ready"
        : codexGuidance && !connection.canLaunch
          ? "codex_unavailable"
          : invalid
            ? "form_invalid"
            : "none";
  useEffect(() => {
    diagnoseConnection("action_blocked", {
      ...connectionConfirmation(integrations.codex_connection),
      endpoint_category: "sandbox_creation",
      profile_id: selected?.id,
      state: connection.state,
      blocked_reason: blockedReason,
      outcome: invalid ? "disabled" : "enabled",
    });
  }, [
    invalid,
    blockedReason,
    connection.state,
    integrations.codex_connection,
    selected?.id,
  ]);
  const chooseOpenAs = (next: OpenAs) => {
    if (next === openAs) return;
    apiAgent.primary.pinSelection();
    setFullAccessKind(undefined);
    setOpenAs(next);
  };
  const choosePermissions = (next: "ask" | "full") => {
    if (!agent) return;
    apiAgent.primary.pinSelection();
    if (next === "ask") setFullAccessKind(undefined);
    else if (warningAcknowledged(ownerID, warningRevision, agent)) setFullAccessKind(agent);
    else setConfirming(agent);
  };
  const requestCreate = () => {
    diagnoseConnection("action_request", {
      ...connectionConfirmation(integrations.codex_connection),
      endpoint_category: "sandbox_creation",
      profile_id: selected?.id,
      outcome: invalid ? "blocked" : "clicked",
    });
    if (invalid) return;
    onCreate(!selection ? { draft: preference }
      : openAs === "terminal" ? { draft: preference, classic: selection }
      // An agent in a chat cannot ask for approval, so a chat always gets full access.
      : { draft: { ...preference, agentFullAccess: true }, headless: selection, ...(peerSelection ? { peer: peerSelection } : {}), messenger, askQuestions });
  };
  const closeEditor = () => { setEditor(null); data.setError(""); };
  const currentProfile = data.profiles.find(profile => profile.id === editor?.base?.id);
  // A selected repository needs its own source to be connected.
  const selectedSource = selectedRepository?.id === repository ? selectedRepository.source : undefined;
  const reason = !selected
    ? "Choose an environment."
    : repositoryQuery.trim() && !repository
          ? "Choose a repository from the results, or clear the search."
          : repository && !(selectedSource ? sourceConnected(integrations, selectedSource) : anySourceConnected(integrations))
            ? `Reconnect ${selectedSource ? repositorySourceName(selectedSource) : "GitLab or GitHub"}, or clear the repository.`
            : !repositoryValid
              ? "Choose an available repository or clear the selection."
              : withAgent && !selection && apiAgent.status === "ready" && selected.status === "ready" && selected.ready
                ? "Choose a model from a connected agent in this environment."
                : pair && !peerSelection && apiAgent.status === "ready" && selected.status === "ready" && selected.ready
                  ? "Choose a peer model from a connected agent in this environment."
                  : "";
  return (
    <>
      {opened && (
        <Portal>
          <FocusTrap active={!suspended && !confirming && !editor}>
            <section
              className="sandbox-design"
              data-screen="new"
              role="dialog"
              aria-modal="true"
              aria-labelledby="design-title"
              tabIndex={-1}
              hidden={suspended}
              style={suspended ? { display: 'none' } : undefined}
              aria-hidden={suspended || !!editor || undefined}
              inert={suspended || !!confirming || !!editor || undefined}
              onKeyDown={(event) => {
                if (event.key === "Escape" && !confirming && !editor) {
                  event.preventDefault();
                  event.stopPropagation();
                  onCancel();
                }
              }}
            >
              <div className="design-scroll" style={{ "--new-sandbox-footer-height": `${footerHeight}px` } as CSSProperties}>
                <header className="design-header">
                  <button
                    type="button"
                    className="design-close"
                    aria-label="Close new sandbox"
                    disabled={saving}
                    onClick={onCancel}
                  >
                    ×
                  </button>
                  <h1
                    id="design-title"
                    className="new-sandbox-title"
                    tabIndex={-1}
                    data-autofocus
                    ref={title}
                  >
                    New sandbox
                  </h1>
                </header>
                <div className="design-content">
                  {!editor && data.error && (
                    <p className="design-hint" role="alert">
                      {data.error}
                    </p>
                  )}
                  <form
                    className="new-sandbox-form design-form"
                    onSubmit={(event) => {
                      event.preventDefault();
                      requestCreate();
                    }}
                  >
                    {recentError && <small role="status">Recent repositories unavailable. Search the repository catalog below.</small>}
                    {incompleteSourcesText(recentIncomplete).map(line => <small key={line} role="status">{line}</small>)}
                    <RepositoryPicker
                      variant="design"
                      value={repository}
                      recentIDs={[]}
                      recentRepositories={recentRepositories}
                      enabled={anySourceConnected(integrations)}
                      opened={opened}
                      onQueryChange={setRepositoryQuery}
                      onChange={setRepository}
                      onValidityChange={(valid) =>
                        setValidation({ id: repository, valid })
                      }
                      onSelectedRepositoryChange={(value) => {
                        setSelectedRepository(value);
                        if (value) onRepositoryResolved?.(value);
                      }}
                    />
                    <EnvironmentSelect
                      profiles={data.profiles}
                      queue={data.queue}
                      statusID={preparationStatusID}
                      selected={data.selected}
                      onSelect={data.select}
                      {...listActions}
                      onRetry={() => void data.retry()}
                    />
                    {withAgent && <section className="design-section design-agents">
                      <div className="design-section-heading">
                        <h2>{pair ? "Agents" : "Agent"}</h2>
                        {openAs === "chat" && !pair && <button type="button" className="design-link" ref={addPeerButton}
                          disabled={!selection} onClick={() => choosePeer(true)}>+ Add peer</button>}
                      </div>
                      {claudeGuidance && <p className="design-hint">Connect {AGENTS.claude.label} in Settings → Integrations.</p>}
                      {apiAgent.status === "loading" && <p className="design-hint" role="status">Loading agent settings…</p>}
                      {apiAgent.status === "failed" && <div className="design-agent-catalog-error">
                        <p className="design-hint" role="status">Agent catalog unavailable.</p>
                        <Button type="button" appearance="compact" variant="secondary" onClick={apiAgent.retry}>Retry catalog</Button>
                      </div>}
                      {pair ? <>
                        <div className="design-participant" role="group" aria-label="Primary">
                          <span className="design-participant-role" aria-hidden="true">Primary</span>
                          <AgentSettings agent={apiAgent.primary} onModel={value => chooseModel(apiAgent.primary, value)} />
                        </div>
                        <div className="design-participant" role="group" aria-label="Peer">
                          <div className="design-section-heading">
                            <span className="design-participant-role" aria-hidden="true">Peer</span>
                            <button type="button" className="design-link" aria-label="Remove peer" onClick={() => choosePeer(false)}>Remove</button>
                          </div>
                          <AgentSettings agent={apiAgent.peer} modelRef={peerModel} onModel={value => chooseModel(apiAgent.peer, value)} />
                        </div>
                      </> : <AgentSettings agent={apiAgent.primary} onModel={value => chooseModel(apiAgent.primary, value)} />}
                      {openAs === "chat" && selection && <p className="design-hint">{pair
                        ? <>You message the primary. The peer is told to review only.<br />Both have full access and work without asking for approval.</>
                        : "Full access. Works without asking for approval."}</p>}
                      <div
                        className="design-codex-guidance"
                        hidden={!codexGuidance || connection.canLaunch}
                      >
                        {connection.state === "not_connected" ? (
                          <p>Connect Codex in Settings → Integrations.</p>
                        ) : (
                          <p>{connection.message}</p>
                        )}
                        {connection.action && onCodexAction && (
                          <button
                            type="button"
                            className="design-link"
                            onClick={() => {
                              saveDraft(ownerID, preference);
                              onCodexAction(connection.action!, {
                                mode: openAs === "terminal" ? "classic" : "headless", agent: apiAgent.retainedSelection,
                                ...(pair && apiAgent.peer.retainedSelection ? { peer: apiAgent.peer.retainedSelection } : {}),
                                ...(messengerChoice ? { messenger: messengerChoice } : {}),
                                ...(openAs === "chat" || askQuestionsChoice !== undefined ? { askQuestions } : {}),
                              });
                            }}
                          >
                            {connection.action === "reconnect"
                              ? "Reconnect Codex"
                              : connection.action === "connect"
                                ? "Connect Codex"
                                : connection.action === "resume"
                                  ? "Continue sign-in"
                                  : "Check connection"}
                          </button>
                        )}
                      </div>
                    </section>}
                    <div className="design-settings">
                      <SettingSelect label="Open as" value={openAs} options={openAsOptions} onChange={chooseOpenAs} />
                      {openAs === "terminal" && <SettingSelect label="Permissions" value={fullAccess ? "full" : "ask"}
                        options={permissionOptions} disabled={!selection} onChange={choosePermissions} />}
                      {/* This project needs a repository: without one it is not offered. */}
                      {openAs === "chat" && <SettingSelect label="Message other sandboxes" value={messenger} disabled={!selection}
                        options={messengerOptions.filter(({ value }) => value !== "project" || repository)} onChange={setMessengerChoice} />}
                      {openAs === "chat" && <SettingSelect label="Ask you questions" value={askQuestions ? "on" : "off"} disabled={!selection}
                        options={askQuestionsOptions} onChange={value => setAskQuestionsChoice(value === "on")} />}
                    </div>
                    <footer className="design-footer new-sandbox-footer" ref={setFooter}>
                      <p
                        className="design-hint"
                        role="status"
                        data-create-reason
                      >
                        {reason}
                      </p>
                      <button
                        type="submit"
                        className="design-primary"
                        disabled={invalid}
                        aria-describedby={selected && selected.status !== "ready" ? preparationStatusID : undefined}
                      >
                        Create sandbox
                      </button>
                    </footer>
                  </form>
                </div>
              </div>
            </section>
          </FocusTrap>
        </Portal>
      )}
      {opened && <ProfileDialog editor={editor} onChange={setEditor} onClose={closeEditor} onClosed={suspended ? undefined : restoreFocus} returnFocus={false}
        saving={saving} current={currentProfile} connectionList={connectionList} error={data.error}
        onReload={() => {
          if (currentProfile) setEditor(startEditor(currentProfile, true));
          data.setError("");
        }}
        onDeletingChange={setSaving}
        onDelete={async base => {
          await data.archive(base);
          const deletingSelection = base.id === data.selected?.id;
          const saved = loadDraft(ownerID);
          // Editing another card need not change the draft. Repair it only
          // if it still refers to the profile that was just deleted.
          const replacement = deletingSelection
            ? data.profiles.find(profile => profile.id === "default")
            : data.selected;
          if (replacement && (deletingSelection || saved?.profile.id === base.id)) {
            const draft = deletingSelection ? preference : saved ?? preference;
            saveDraft(ownerID, {
              ...draft,
              profile: { id: replacement.id, revision: replacement.revision },
              agentFullAccess: replacement.definition.tools.some(tool => tool.id === draft.launch) && draft.agentFullAccess,
            });
          }
          closeEditor();
        }}
        onDiscardCandidate={base => {
          setSaving(true);
          void data.discardCandidate(base).then(closeEditor).catch(() => {}).finally(() => setSaving(false));
        }}
        onSave={() => {
          if (!editor) return;
          setSaving(true);
          void data.saveEditor(editor, connectionList, setEditor).then(profile => {
            data.select(profile);
            closeEditor();
          }).catch(() => {}).finally(() => setSaving(false));
        }} />}
      <FullAccessConfirmation
        provider={confirming ? AGENTS[confirming].label : undefined}
        opened={!!confirming}
        remember={remember}
        onRemember={setRemember}
        onCancel={() => setConfirming(null)}
        onConfirm={() => {
          setConfirming(null);
          // The environment or a connection may have changed the agent meanwhile.
          if (!confirming || confirming !== agent || !canLaunchAgent(integrations, confirming)) return;
          setFullAccessKind(confirming);
          if (remember) acknowledgeWarning(ownerID, warningRevision, confirming);
        }}
      />
    </>
  );
}
