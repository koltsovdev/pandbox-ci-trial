import type { Ref } from "react";
import { AgentMark } from "../../AgentMark";
import { Select } from "../../ui/Select";
import type { ParticipantSelection } from "./useAPIAgentSelection";

/** The model and effort of one agent of the conversation, on one line. */
export function AgentSettings({ agent, onModel, modelRef }: { agent: ParticipantSelection; onModel: (value: string) => void; modelRef?: Ref<HTMLButtonElement> }) {
  return <div className="design-agent-settings">
    <Select label="Model" value={agent.modelValue} triggerRef={modelRef}
      display={agent.kind && agent.model
        ? <span className="design-agent-model"><AgentMark kind={agent.kind} size="model" /><span>{agent.model.label}</span></span>
        : "Choose a model"}
      disabled={!agent.modelOptions.length}
      onChange={onModel} fitViewport dropdownWidth="max(100%, min(18rem, calc(100vw - 3rem)))"
      getOptions={() => ({ groups: agent.modelOptions.map(({ kind, ...group }) => ({
        ...group,
        options: group.options.map(option => ({ ...option, symbol: <AgentMark kind={kind} size="model" /> })),
      })) })} />
    <Select label="Reasoning effort" value={agent.effort?.id ?? null}
      display={agent.effort ? `${agent.effort.label} effort` : "Effort"} disabled={!agent.selection}
      onChange={agent.chooseEffort} fitViewport
      getOptions={() => ({ groups: [{ options: agent.efforts.map(({ id, label }) => ({ value: id, title: label })) }] })} />
  </div>;
}
