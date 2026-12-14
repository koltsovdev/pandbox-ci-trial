import type { AgentKind } from "../../agents";

export type ConversationIntegration = "mattermost" | "telegram";

export type ConversationSummary = {
  id: string;
  status: string;
  created_at: string;
  integration?: ConversationIntegration;
  integration_unknown?: boolean;
};

export type AgentContext = {
  used: number;
  limit?: number | null;
  window?: number | null;
  threshold?: number | null;
  percentage_base?: "threshold" | "window";
};

type RunningProcess = { generation: number; execution_id: string };

export type ConversationParticipant = {
  role: "primary" | "peer";
  agent: { kind: AgentKind; model?: string; effort?: string };
  generation: number;
  execution_id?: string;
  context?: AgentContext;
  selection?: RunningProcess & { model?: string; effort?: string };
  process?: RunningProcess;
};

export type ConversationSnapshot = {
  id: string;
  session_id: string;
  status: "provisioning" | "active" | "stopping" | "stopped" | "failed";
  state_seq: number;
  service_controlled?: boolean;
  participants: ConversationParticipant[];
  /** What the sandbox gives the conversation: absent when the messenger is off. */
  messenger?: "on" | "unsupported";
  messenger_scope?: "project";
};

export type AnchorKind = "thinking" | "text" | "working" | "standalone";

export type HistoryAnchor = { seq: number; kind: AnchorKind; role?: "primary" | "peer" };

type HistoryChildPart = "thinking" | "text" | "tool_start" | "tool_result" | "outcome";
export type HistoryEdgeKind = "turn" | "thinking";
type HistoryScope = { turn_id?: string; execution_id?: string; generation?: number };

export type HistoryPlacement = {
  anchor_seq?: number;
  anchor_kind?: AnchorKind;
  part: "root" | HistoryChildPart | "continuation";
  tool_start_seq?: number;
  tool_invocation_ref?: string;
  inherited?: HistoryEdgeKind;
  inherited_before?: number;
  child_part?: HistoryChildPart;
};

export type HistoryAnchorEdge = {
  role: "primary" | "peer";
  kind: HistoryEdgeKind;
  scope?: HistoryScope;
  anchor_seq?: number;
  anchor_kind?: AnchorKind;
  inherited?: HistoryEdgeKind;
};

export type HistoryPageEdges = { before: number; edges: HistoryAnchorEdge[] };

export type HistoryEvent = {
  conversation_id: string;
  seq: number;
  type: string;
  role?: "primary" | "peer";
  agent?: string;
  generation?: number;
  execution_id?: string;
  turn_id?: string;
  at: string;
  placement?: HistoryPlacement;
  data?: Record<string, unknown>;
};

export type HistoryPage = {
  events: HistoryEvent[];
  anchors?: HistoryAnchor[];
  anchor_edges?: HistoryAnchorEdge[];
  floor: number;
  published_through: number;
  next_before: number;
  next_after: number;
  has_more: boolean;
};

export type HistoryCursor = { before: number; after?: never } | { after: number; before?: never };
