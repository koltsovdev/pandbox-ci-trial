// @vitest-environment jsdom
import { MantineProvider } from "@mantine/core";
import { act, cleanup, render, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { api, type OwnerView, type Session } from "../../api";
import { HeadlessSandboxView } from "../../HeadlessSandboxView";
import { OwnerViewProvider } from "../account/OwnerViewProvider";
import "../conversationHistory/ConversationFeed";
import { outboxFor, type ConversationOutbox } from "../conversationHistory/outbox";
import type { HistoryPage } from "../conversationHistory/types";
import { useReadReceipt } from "./useReadReceipt";

vi.mock("./useReadReceipt", () => ({ useReadReceipt: vi.fn() }));

const conversation = (id: string) => ({ id, status: "stopped", created_at: "2026-10-08" });
const sandbox = {
  id: "sandbox", display_title: "Chat", status: "ready", launch_mode: "headless", session_integration: "none", capabilities: [],
  created_at: "2026-10-08", unread: 3,
} as unknown as Session;

const page = (events: HistoryPage["events"]): HistoryPage => ({
  events, floor: 0, published_through: 12, next_before: 0, next_after: 12, has_more: false,
});
const answer: HistoryPage["events"][number] = {
  conversation_id: "current", seq: 12, type: "agent.text", role: "primary", at: "2026-10-08T12:00:00Z", data: { text: "Answer" },
};
let stream: EventTarget;
beforeEach(() => {
  vi.mocked(useReadReceipt).mockClear();
  vi.stubGlobal("matchMedia", () => ({ matches: false, addEventListener: vi.fn(), removeEventListener: vi.fn() }));
  vi.stubGlobal("EventSource", vi.fn(function () {
    stream = Object.assign(new EventTarget(), { close: () => {}, readyState: 1 });
    return stream;
  }));
  const pending = new Promise<never>(() => {});
  vi.spyOn(api, "agents").mockReturnValue(pending);
  vi.spyOn(api, "conversationSnapshot").mockReturnValue(pending);
  vi.spyOn(api, "sessionConversations").mockResolvedValue({ current: conversation("current"),
    conversations: [conversation("current"), conversation("older")] });
  vi.spyOn(api, "conversationEventsPage").mockResolvedValue(page([]));
});
afterEach(() => {
  cleanup();
  window.localStorage.clear();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

async function open(historyId?: string, hidden_feed_sources: OwnerView["hidden_feed_sources"] = [], outboxes = new Map<string, ConversationOutbox>()) {
  const settings = vi.spyOn(api, "ownerViewSettings").mockResolvedValue({ revision: 1, view: {
    group_by_repository: true, hidden_feed_sources, session_show: "all",
  } });
  render(<MantineProvider><OwnerViewProvider ownerID="owner">
    <HeadlessSandboxView sandbox={sandbox} historyId={historyId} outboxes={outboxes} onDelete={vi.fn()} />
  </OwnerViewProvider></MantineProvider>);
  await waitFor(() => expect(settings).toHaveBeenCalled());
  return (value: object) => waitFor(() =>
    expect(vi.mocked(useReadReceipt).mock.lastCall?.[0]).toMatchObject({ sandbox: "sandbox", ...value }));
}

it("reads the conversation its count belongs to", async () => {
  const receipt = await open();
  await receipt({ conversationID: "current", unread: true, through: 12 });
});

it("does not take the count for an older conversation", async () => {
  const receipt = await open("older");
  await receipt({ conversationID: "older", unread: false });
});

it("confirms nothing while the filter hides the primary agent", async () => {
  const receipt = await open(undefined, ["primary"]);
  await receipt({ conversationID: "current", unread: false });
});

it("ends the history at the last saved row, above the sends still waiting", async () => {
  vi.mocked(api.conversationEventsPage).mockResolvedValue(page([answer]));
  vi.spyOn(api, "sendConversationMessage").mockReturnValue(new Promise(() => {}));
  const outboxes = new Map<string, ConversationOutbox>();
  const receipt = await open(undefined, [], outboxes);
  await receipt({ lastIndex: 0, through: 12 });
  const outbox = outboxFor(outboxes, "current", "sandbox");
  await act(async () => {
    outbox.edit("A long message\n".repeat(200));
    outbox.send();
  });
  expect(outbox.getSnapshot().sends).toHaveLength(1);
  await receipt({ lastIndex: 0, through: 12 });
});

it("has no end while only waiting sends are in the feed", async () => {
  vi.spyOn(api, "sendConversationMessage").mockReturnValue(new Promise(() => {}));
  const outboxes = new Map<string, ConversationOutbox>();
  const outbox = outboxFor(outboxes, "current", "sandbox");
  outbox.edit("First message");
  outbox.send();
  const receipt = await open(undefined, [], outboxes);
  await receipt({ lastIndex: -1, through: 12 });
});

it("does not know the end after newer messages failed to load", async () => {
  const receipt = await open();
  await receipt({ through: 12 });
  vi.mocked(api.conversationEventsPage).mockRejectedValueOnce(new TypeError("Failed to fetch"));
  await act(async () => { stream.dispatchEvent(new Event("conversation")); });
  await receipt({ through: undefined });
  await act(async () => { stream.dispatchEvent(new Event("conversation")); });
  await receipt({ through: 12 });
});

it("does not know the end while live updates are disconnected", async () => {
  const receipt = await open();
  await receipt({ through: 12 });
  await act(async () => { stream.dispatchEvent(new Event("error")); });
  await receipt({ through: undefined });
});
