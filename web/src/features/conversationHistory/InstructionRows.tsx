import type { ReactNode } from "react";
import { AGENTS, isAgentKind } from "../../agents";
import { Details, type Expansion } from "./HistoryCard";
import type { FeedPost } from "./projectFeed";
import { isRestart, textField } from "./rows";
import type { HistoryEvent } from "./types";

type InstructionProps = { row: FeedPost; expansion: Expansion; pair: boolean };

/** Keep the recorded text intact and use the scroll area of the feed. */
function FullText({ id, title, caption, value, expansion }: { id: string; title: string; caption?: string; value?: string; expansion: Expansion }) {
  if (!value) return null;
  return <Details id={id} title={title} expansion={expansion}>
    {caption && <p className="history-muted">{caption}</p>}
    <pre className="history-full-text">{value}</pre>
  </Details>;
}

export function ReadyRow({ row, expansion, pair, agents }: InstructionProps & { agents: ReadonlyMap<string, string> }) {
  const data = row.event.data;
  const names = [...agents.values()];
  return <>
    <p className="history-message-body">{names.length > 1 ? "Pair is ready" : "Ready"}{names.length > 0 ? `: ${names.join(" and ")}.` : "."}</p>
    {data?.instructions_follow === true && <p className="history-hint">
      {data.asks_questions === true && "“Ask you questions” is on. "}
      {pair ? "Each agent gets its" : "The agent gets its"} instructions with its first message, and they appear here.
    </p>}
    <FullText id={`${row.key}/environment`} title="Environment guide" value={textField(data, "environment_guide")} expansion={expansion}
      caption={`Prepared by Pandbox for the instruction files of ${pair ? "both agents" : "the agent"}.`} />
  </>;
}

function instructionsTitle(event: HistoryEvent, pair: boolean) {
  const name = isAgentKind(event.agent) ? AGENTS[event.agent].label : "the agent";
  const role = event.role === "peer" ? " (Peer)" : pair ? " (Primary)" : "";
  return `Instructions for ${name}${role}`;
}

export function ProcessStart({ row, expansion, pair, children }: InstructionProps & { children: ReactNode }) {
  const restart = isRestart(row.event);
  return <>
    {restart && children}
    <FullText id={`${row.key}/instructions`} title={restart ? "New instructions" : instructionsTitle(row.event, pair)}
      value={row.instructions} expansion={expansion} />
  </>;
}

export function MessengerNotice({ row, expansion }: { row: FeedPost; expansion: Expansion }) {
  const data = row.event.data;
  return <>
    <p className="history-message-body">Messenger is {data?.state === "on" ? "on" : "off"} now.</p>
    <FullText id={`${row.key}/told`} title="What Codex was told" value={textField(data, "text")} expansion={expansion} />
  </>;
}
