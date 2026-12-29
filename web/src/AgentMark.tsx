import { agentBadgeURL, type AgentKind } from "./agents";

const markSizes = { limit: 14, header: 16, model: 18, launch: 20 } as const;

export function AgentMark({ kind, size }: { kind: AgentKind; size: keyof typeof markSizes }) {
  const pixels = markSizes[size];
  return <img src={agentBadgeURL(kind)} width={pixels} height={pixels} alt="" />;
}
