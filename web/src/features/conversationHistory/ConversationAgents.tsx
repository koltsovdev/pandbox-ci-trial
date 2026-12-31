import { Popover } from "@mantine/core";
import { AgentMark } from "../../AgentMark";
import { AGENTS, isAgentKind } from "../../agents";
import { selectionLabels } from "../../agentCatalog";
import type { AgentCatalog, Session } from "../../api";
import { compactNumber, formatNumber } from "../../ui/formatNumber";
import { contextMeasurement } from "./useConversationSnapshot";
import type { ConversationParticipant } from "./types";

/** What the running agent uses, which can differ from what the conversation started with. */
export function currentSelection(participant: ConversationParticipant) {
  const { agent, selection, process } = participant;
  const current = selection?.generation === participant.generation && selection.execution_id === (process?.execution_id ?? participant.execution_id)
    ? selection : agent;
  return { kind: agent.kind, model: current.model ?? "", effort: current.effort ?? "" };
}

/** Each agent in words, for the header, its details and the integration status. */
export function agentRows(catalog: AgentCatalog, participants: ConversationParticipant[]) {
  return participants.map(participant => {
    const selection = currentSelection(participant);
    const measurement = contextMeasurement(participant.context);
    const threshold = participant.context?.percentage_base === "threshold";
    return {
      ...agentRow(catalog, selection, participants.length > 1 ? participant.role === "peer" ? "Peer" : "Primary" : undefined),
      measurement,
      meterLabel: `${participant.role === "peer" ? "Peer" : "Primary"} ${threshold ? "compaction threshold" : "context window"}`,
      usage: !measurement ? "Context unknown"
        : measurement.base === undefined ? `${formatNumber(measurement.used)} tokens`
        : `${formatNumber(measurement.used)} / ${formatNumber(measurement.base)} tokens${threshold ? " of compaction threshold" : ""}`,
    };
  });
}

function agentRow(catalog: AgentCatalog, selection: Session["agent_selection"], role?: "Primary" | "Peer") {
  const { model, effort } = selectionLabels(catalog, selection);
  const kind = selection && isAgentKind(selection.kind) ? selection.kind : undefined;
  return { role, kind, model: model || "Model unavailable", effort,
    identity: [role, kind && AGENTS[kind].label, model || "Model unavailable", effort].filter(Boolean).join(" · ") };
}

type Row = ReturnType<typeof agentRow> & Partial<ReturnType<typeof agentRows>[number]>;

/** The agents of a conversation, or the sandbox's own selection until the conversation is read. */
export function ConversationAgents({ participants, selection, catalog }: {
  participants?: ConversationParticipant[]; selection: Session["agent_selection"]; catalog: AgentCatalog;
}) {
  const rows: Row[] = participants?.length ? agentRows(catalog, participants) : [agentRow(catalog, selection)];
  return <section className="headless-agents" aria-label="Agents" data-pair={rows.length > 1 || undefined}>
    {rows.map(({ role, kind, model, effort, measurement, meterLabel }) => <div className="headless-agent" key={role ?? "agent"}>
      <div className="headless-agent-line">
        {kind && <AgentMark kind={kind} size="header" />}
        {role && <span className="headless-agent-role">{role}</span>}
        <span className="headless-agent-model">{model}</span>
        {effort && <span className="headless-agent-effort">· {effort}</span>}
        {measurement && <span className="headless-agent-usage"><span>{compactNumber(measurement.used)}</span>
          {measurement.base !== undefined && ` / ${compactNumber(measurement.base)}`}</span>}
      </div>
      {measurement?.base !== undefined && <progress aria-label={meterLabel}
        aria-valuetext={`${formatNumber(measurement.used)} of ${formatNumber(measurement.base)} tokens, ${measurement.percentage}%`}
        value={Math.min(measurement.used, measurement.base)} max={measurement.base} />}
    </div>)}
    {/* The button covers the row instead of holding it: the content of a button loses its meters. */}
    <Popover position="bottom-start" offset={{ mainAxis: 5, crossAxis: 8 }} width={360} shadow="md" trapFocus returnFocus
      classNames={{ dropdown: "headless-status-popover" }}>
      <Popover.Target><button type="button" className="headless-agents-details" aria-label="Agent details" /></Popover.Target>
      <Popover.Dropdown>
        {rows.map(({ role, identity, usage }) => <div key={role ?? "agent"}>
          <strong>{identity}</strong>
          {usage && <p>{usage}</p>}
        </div>)}
      </Popover.Dropdown>
    </Popover>
  </section>;
}
