import { useEffect, useState } from "react";
import { useAgentCatalog } from "../../agentCatalog";
import { AGENT_KINDS, canLaunchAgent, type AgentKind } from "../../agents";
import { api, type AgentSelection, type EnvironmentProfile, type IntegrationStatus, type MessengerMode, type RecentAgentModel, type RecentConversationConfiguration } from "../../api";
import { messengerMode } from "../messenger/messenger";

const providerLabels: Record<AgentKind, string> = { codex: "OpenAI", claude: "Anthropic" };
const recentReadTimeoutMs = 10_000;
const visibleModelCount = 3;
const defaultEffort = "medium";

type ModelChoice = Omit<AgentSelection, "effort"> & { effort?: string };
const modelKey = ({ kind, model }: ModelChoice) => `${kind}:${model}`;

type Options = {
  opened: boolean;
  enabled: boolean;
  ownerID: string;
  preferredKind?: AgentKind;
  integrations: IntegrationStatus;
  profile: EnvironmentProfile | null;
  retrySelection?: AgentSelection;
  retryPeer?: AgentSelection;
};

/** The owner's models, latest success first. Both agents of a pair succeed at once: its primary comes first. */
function recentAgents(configurations: RecentConversationConfiguration[], models: RecentAgentModel[]) {
  const time = (model: RecentAgentModel) => Date.parse(model.succeeded_at ?? "") || 0;
  const history = configurations.flatMap(({ participants, succeeded_at }) =>
    participants.map(({ role, agent }) => ({ role, agent: { ...agent, succeeded_at } })));
  const successKey = (agent: RecentAgentModel) => `${time(agent)}:${modelKey(agent)}`;
  const peers = new Set(history.filter(({ role, agent }) => role === "peer" && time(agent)).map(({ agent }) => successKey(agent)));
  for (const { role, agent } of history) if (role === "primary") peers.delete(successKey(agent));
  return [...models, ...history.map(({ agent }) => agent)].sort((a, b) =>
    time(b) - time(a) || Number(peers.has(successKey(a))) - Number(peers.has(successKey(b))));
}

export function useAPIAgentSelection({ opened, enabled, ownerID, preferredKind, integrations, profile, retrySelection, retryPeer }: Options) {
  const { catalog, status, retry } = useAgentCatalog(enabled);
  const [recents, setRecents] = useState<RecentAgentModel[]>([]);
  const [recentPeers, setRecentPeers] = useState<AgentSelection[]>([]);
  // The choices of the newest successful create are the next defaults.
  const [lastMessenger, setLastMessenger] = useState<MessengerMode>();
  const [lastAskQuestions, setLastAskQuestions] = useState(false);
  const [choice, setChoice] = useState<ModelChoice>();
  const [peerChoice, setPeerChoice] = useState<ModelChoice>();
  useEffect(() => { setChoice(undefined); setPeerChoice(undefined); }, [opened, ownerID]);
  useEffect(() => {
    setRecents([]);
    setRecentPeers([]);
    setLastMessenger(undefined);
    setLastAskQuestions(false);
    if (!enabled) return;
    const controller = new AbortController();
    const signal = AbortSignal.any([controller.signal, AbortSignal.timeout(recentReadTimeoutMs)]);
    api.recentConversationConfigurations(signal).then(
      response => {
        if (controller.signal.aborted) return;
        const configurations = response?.configurations ?? [];
        setRecents(recentAgents(configurations, response?.models ?? []));
        setRecentPeers(configurations.flatMap(({ participants }) =>
          participants.filter(({ role }) => role === "peer").map(({ agent }) => agent)));
        setLastMessenger(configurations[0] ? messengerMode(configurations[0]) : undefined);
        setLastAskQuestions(configurations[0]?.ask_questions === true);
      },
      () => { if (!controller.signal.aborted) { setRecents([]); setRecentPeers([]); } },
    );
    return () => controller.abort();
  }, [enabled, ownerID]);

  // Older successful conversations seed recents until they age out of the combined list.
  const recentModels = new Map<string, AgentSelection>();
  for (const agent of recents) {
    if (!recentModels.has(modelKey(agent))) recentModels.set(modelKey(agent), agent);
  }
  const providers = AGENT_KINDS.flatMap(kind => {
    const entry = catalog[kind];
    if (!canLaunchAgent(integrations, kind) || !entry?.models.length) return [];
    const offered = new Map(entry.models.map(model => [model.id, model]));
    const recent = [...recentModels.values()].filter(agent => agent.kind === kind && offered.has(agent.model));
    const recentIDs = new Set(recent.map(agent => agent.model));
    const models = [...recent.map(agent => offered.get(agent.model)!), ...entry.models.filter(model => !recentIDs.has(model.id))];
    // A profile that is still preparing offers the agents it will have; Create waits for it.
    const tools = [profile?.definition, profile?.ready ?? profile?.definition];
    const eligible = entry.efforts.length > 0 && tools.every(set => set?.tools.some(tool => tool.id === kind));
    return [{kind, models, eligible, visibleCount: recent.length ? Math.min(visibleModelCount, recent.length) : visibleModelCount}];
  });
  const eligibleProviders = providers.filter(provider => provider.eligible);
  const offersModel = (agent: ModelChoice) => eligibleProviders.some(provider =>
    provider.kind === agent.kind && provider.models.some(model => model.id === agent.model));
  const mostRecent = [...recentModels.values()].find(offersModel);
  const modelOptions = providers.map(({kind, models, eligible, visibleCount}) => ({
    kind, label: providerLabels[kind], visibleCount,
    options: models.map(model => ({value: modelKey({kind, model: model.id}), title: model.label, disabled: !eligible})),
  }));

  const participant = (chosen: ModelChoice | undefined, fallbackKind: AgentKind | undefined, choose: (value: ModelChoice) => void) => {
    const kind = chosen?.kind ?? fallbackKind;
    const provider = providers.find(item => item.kind === kind);
    const model = chosen ? catalog[chosen.kind]?.models.find(model => model.id === chosen.model) : provider?.models[0];
    const recentEffort = model && kind ? recentModels.get(modelKey({kind, model: model.id}))?.effort : undefined;
    const efforts = kind ? catalog[kind]?.efforts ?? [] : [];
    const effort = efforts.find(option => option.id === (chosen?.effort ?? recentEffort)) ??
      efforts.find(option => option.id === defaultEffort) ?? efforts[0];
    const retainedSelection = kind && model && effort ? {kind, model: model.id, effort: effort.id} : undefined;
    const selection = provider?.eligible ? retainedSelection : undefined;
    return {
      kind, model, effort, efforts, selection, retainedSelection, modelOptions,
      pinSelection: () => { if (selection) choose(selection); },
      chooseEffort: (id: string) => { if (selection) choose({...selection, effort: id}); },
      chooseModel: (value: string) => {
        for (const {kind, models} of eligibleProviders) {
          const model = models.find(model => modelKey({kind, model: model.id}) === value);
          if (model) {
            choose(kind === selection?.kind && model.id === selection.model ? selection : {kind, model: model.id});
            return kind;
          }
        }
      },
      modelValue: kind && model ? modelKey({kind, model: model.id}) : null,
    };
  };

  const savedProvider = eligibleProviders.find(provider => provider.kind === preferredKind);
  const primary = participant(choice ?? retrySelection,
    savedProvider?.kind ?? mostRecent?.kind ?? eligibleProviders[0]?.kind ?? preferredKind, setChoice);
  // Until the owner picks one, the peer is the last successful one, then
  // another provider's agent, then a second agent like the primary.
  const otherProvider = eligibleProviders.find(provider => provider.kind !== primary.kind);
  const peer = participant(peerChoice ?? retryPeer ?? recentPeers.find(offersModel) ??
    (otherProvider ? undefined : primary.retainedSelection), otherProvider?.kind, setPeerChoice);

  return {
    ...primary, primary, peer, status, retry, lastMessenger, lastAskQuestions,
  };
}

export type ParticipantSelection = ReturnType<typeof useAPIAgentSelection>["peer"];
