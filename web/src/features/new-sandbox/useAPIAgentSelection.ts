import { useEffect, useState } from "react";
import { useAgentCatalog } from "../../agentCatalog";
import { AGENT_KINDS, canLaunchAgent, type AgentKind } from "../../agents";
import { api, type AgentSelection, type EnvironmentProfile, type IntegrationStatus, type MessengerMode, type RecentAgentModel } from "../../api";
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
};

export function useAPIAgentSelection({ opened, enabled, ownerID, preferredKind, integrations, profile, retrySelection }: Options) {
  const { catalog, status, retry } = useAgentCatalog(enabled);
  const [recents, setRecents] = useState<RecentAgentModel[]>([]);
  // The messenger position of the newest successful create is the next default.
  const [lastMessenger, setLastMessenger] = useState<MessengerMode>();
  const [choice, setChoice] = useState<ModelChoice>();
  useEffect(() => { setChoice(undefined); }, [opened, ownerID]);
  useEffect(() => {
    setRecents([]);
    setLastMessenger(undefined);
    if (!enabled) return;
    const controller = new AbortController();
    const signal = AbortSignal.any([controller.signal, AbortSignal.timeout(recentReadTimeoutMs)]);
    api.recentConversationConfigurations(signal).then(
      response => {
        if (controller.signal.aborted) return;
        const history = response?.configurations?.flatMap(({participants, succeeded_at}) =>
          participants.map(({agent}) => ({...agent, succeeded_at}))) ?? [];
        const time = (model: RecentAgentModel) => Date.parse(model.succeeded_at ?? "") || 0;
        setRecents([...(response?.models ?? []), ...history].sort((a, b) => time(b) - time(a)));
        const newest = response?.configurations?.[0];
        setLastMessenger(newest ? messengerMode(newest) : undefined);
      },
      () => { if (!controller.signal.aborted) setRecents([]); },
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
    const eligible = entry.efforts.length > 0 && !!profile?.ready?.tools.some(tool => tool.id === kind) &&
      profile.definition.tools.some(tool => tool.id === kind);
    return [{kind, models, eligible, visibleCount: recent.length ? Math.min(visibleModelCount, recent.length) : visibleModelCount}];
  });
  const eligibleProviders = providers.filter(provider => provider.eligible);
  const mostRecent = [...recentModels.values()].find(agent => eligibleProviders.some(provider =>
    provider.kind === agent.kind && provider.models.some(model => model.id === agent.model)));
  const chosen = choice ?? retrySelection;
  const savedProvider = eligibleProviders.find(provider => provider.kind === preferredKind);
  const kind = chosen?.kind ?? savedProvider?.kind ?? mostRecent?.kind ?? eligibleProviders[0]?.kind ?? preferredKind;
  const provider = providers.find(item => item.kind === kind);
  const model = chosen ? catalog[chosen.kind]?.models.find(model => model.id === chosen.model) : provider?.models[0];
  const recentEffort = model && kind ? recentModels.get(modelKey({kind, model: model.id}))?.effort : undefined;
  const efforts = kind ? catalog[kind]?.efforts ?? [] : [];
  const effort = efforts.find(option => option.id === (chosen?.effort ?? recentEffort)) ??
    efforts.find(option => option.id === defaultEffort) ?? efforts[0];
  const retainedSelection = kind && model && effort ? {kind, model: model.id, effort: effort.id} : undefined;
  const selection = provider?.eligible ? retainedSelection : undefined;
  const modelOptions = providers.map(({kind, models, eligible, visibleCount}) => ({
    kind, label: providerLabels[kind], visibleCount,
    options: models.map(model => ({value: modelKey({kind, model: model.id}), title: model.label, disabled: !eligible})),
  }));

  return {
    status, retry, kind, model, modelOptions, effort, efforts, selection, retainedSelection, lastMessenger,
    pinSelection: () => { if (selection) setChoice(selection); },
    chooseEffort: (id: string) => { if (selection) setChoice({...selection, effort: id}); },
    chooseModel: (value: string) => {
      for (const {kind, models} of eligibleProviders) {
        const model = models.find(model => modelKey({kind, model: model.id}) === value);
        if (model) {
          setChoice(kind === selection?.kind && model.id === selection.model ? selection : {kind, model: model.id});
          return kind;
        }
      }
    },
    modelValue: kind && model ? modelKey({kind, model: model.id}) : null,
  };
}
