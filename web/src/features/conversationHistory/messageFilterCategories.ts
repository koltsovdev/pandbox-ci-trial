export const historyInputAuthor = "User";

export const messageFilterCategories = [
  { id: "primary", label: "Primary", messengerOptional: false, ownerSources: ["primary"] },
  { id: "peer", label: "Peer", messengerOptional: true, ownerSources: ["peer"] },
  { id: "input", label: `${historyInputAuthor} messages`, messengerOptional: false, ownerSources: ["input"] },
  { id: "tools", label: "Tool calls", messengerOptional: true, ownerSources: ["tools"] },
  { id: "peers", label: "Messages between agents", messengerOptional: true, ownerSources: ["peers", "sandbox"] },
  { id: "system", label: "System notices", messengerOptional: true, ownerSources: ["system"] },
] as const;

export type MessageFilterCategory = typeof messageFilterCategories[number];
export type HistorySource = MessageFilterCategory["id"];
