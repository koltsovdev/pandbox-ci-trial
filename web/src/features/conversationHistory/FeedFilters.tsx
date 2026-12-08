import { useMemo } from "react";
import { AGENTS, isAgentKind } from "../../agents";
import { OptionsMenuCheckbox } from "../../ui/OptionsPopover";
import { useOwnerView } from "../account/OwnerViewProvider";
import { messageFilterCategories, type HistorySource, type MessageFilterCategory } from "./messageFilterCategories";
import type { ConversationParticipant } from "./types";

export function useFeedFilters(participants?: ConversationParticipant[]) {
  const { view, setFeedSourcesHidden } = useOwnerView();
  const solo = participants !== undefined && !participants.some(participant => participant.role === "peer");
  const hidden = useMemo(() => {
    const stored = new Set(view.hidden_feed_sources);
    // Either legacy preference keeps the combined category hidden.
    return new Set(messageFilterCategories.filter(category => (!solo || category.id !== "peer") &&
      category.ownerSources.some(source => stored.has(source))).map(category => category.id));
  }, [solo, view.hidden_feed_sources]);
  return { hidden, onChange: (category: MessageFilterCategory, visible: boolean) => setFeedSourcesHidden(category.ownerSources, !visible) };
}

export function FeedFilters({ hidden, onChange, participants }: {
  hidden: Set<HistorySource>; onChange: (category: MessageFilterCategory, visible: boolean) => void;
  participants?: ConversationParticipant[];
}) {
  const { error } = useOwnerView();
  const agents = new Map((participants ?? []).flatMap(({ role, agent }) =>
    isAgentKind(agent.kind) ? [[role, AGENTS[agent.kind].label] as const] : []));
  const pair = Boolean(participants?.some(participant => participant.role === "peer"));
  const categories = messageFilterCategories.filter(category => pair || category.id !== "peer");
  return <div role="group" aria-label="Filter messages" className="ui-options-section">
    <div className="ui-options-section-heading" aria-hidden="true">Filter messages</div>
    {categories.map(category => {
      const { id, label } = category;
      const agentRole = id === "primary" || id === "peer";
      const agent = agentRole ? agents.get(id) : undefined;
      const name = pair && agent ? `${label} · ${agent}` : agent ?? (agentRole && !pair ? "Agent" : label);
      return <OptionsMenuCheckbox key={id} label={name} checked={!hidden.has(id)}
        onChange={visible => onChange(category, visible)} />;
    })}
    {error && <p role="alert">{error}</p>}
  </div>;
}
