// @vitest-environment jsdom
import { MantineProvider } from "@mantine/core";
import { act, cleanup, fireEvent, render, renderHook, screen, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { api, type OwnerView, type OwnerViewSettings, type Session } from "../../api";
import { HeadlessSandboxView } from "../../HeadlessSandboxView";
import { OwnerViewProvider } from "../account/OwnerViewProvider";
import { confirmAccessReady } from "../auth/authContext";
import { DateTimeProvider } from "../../ui/DateTime";
import { ConversationFeed } from "../conversationHistory/ConversationFeed";
import { outboxFor, type ConversationOutbox } from "../conversationHistory/outbox";
import type { HistoryPage } from "../conversationHistory/types";
import { useConversationHistory } from "../conversationHistory/useConversationHistory";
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
const scrollTo = Element.prototype.scrollTo;
let stream: EventTarget;
let update: (values: Partial<Session>) => void;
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
  Element.prototype.scrollTo = scrollTo;
  window.localStorage.clear();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

async function open(historyId?: string, hidden_feed_sources: OwnerView["hidden_feed_sources"] = [], outboxes = new Map<string, ConversationOutbox>(), first_unread_seq?: number) {
  const settings = vi.spyOn(api, "ownerViewSettings").mockResolvedValue({ revision: 1, view: {
    group_by_repository: true, hidden_feed_sources, session_show: "all",
  } });
  const chat = (values: Partial<Session>) => <MantineProvider><OwnerViewProvider ownerID="owner">
    <HeadlessSandboxView sandbox={{ ...sandbox, ...values }} historyId={historyId} outboxes={outboxes} onDelete={vi.fn()} />
  </OwnerViewProvider></MantineProvider>;
  const { rerender } = render(chat({ first_unread_seq }));
  update = values => rerender(chat(values));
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

const message = (seq: number) => ({ ...answer, seq, data: { text: `Answer ${seq}` } });
const requests = () => vi.mocked(api.conversationEventsPage).mock.calls.map(([, cursor]) => cursor);
const streams = () => vi.mocked(EventSource).mock.calls.map(([url]) => String(url));
const layout = () => vi.spyOn(Element.prototype, "clientHeight", "get").mockReturnValue(500);

it("opens at the first unread message with one request when the chat ends on its page", async () => {
  vi.mocked(api.conversationEventsPage).mockResolvedValue({ ...page([message(8), message(12)]), floor: 7 });
  const receipt = await open(undefined, [], undefined, 8);
  await receipt({ firstUnread: 8, through: 12, paused: false });
  expect(requests()).toEqual([{ after: 7 }]);
  expect(streams()).toEqual(["/v1/conversations/current/events?after=12"]);
});

function delayedScroll() {
  layout();
  const height = vi.spyOn(Element.prototype, "scrollHeight", "get").mockReturnValue(3000);
  vi.spyOn(HTMLElement.prototype, "offsetHeight", "get").mockImplementation(function (this: HTMLElement) {
    return this.hasAttribute("data-history-day") ? 48 : 72;
  });
  // The DOM moves synchronously but the virtualizer has not received a scroll event yet.
  Element.prototype.scrollTo = function (options?: ScrollToOptions | number) {
    if (typeof options === "object") this.scrollTop = options.top ?? 0;
  };
  return height;
}

function Chat({ firstUnread }: { firstUnread?: number }) {
  const state = useConversationHistory("current", true, firstUnread);
  return <ConversationFeed active sandbox="sandbox" conversationID="current" state={state}
    hidden={new Set()} unread firstUnread={firstUnread} composerOverlay={null} />;
}

it("stays at the end when earlier messages arrive above a page of folded calls before the scroll event", async () => {
  delayedScroll().mockImplementation(function (this: Element) {
    const height = this.querySelector("ol")?.style.height;
    return Math.max(this.clientHeight, parseFloat(height || "0"));
  });
  const calls: HistoryPage["events"] = [11, 12].map(seq => ({
    ...answer, seq, type: "agent.tool",
    data: { tool_id: "call", name: "Bash", phase: seq === 11 ? "started" : "completed" },
    placement: { anchor_seq: 10, anchor_kind: "text", part: seq === 11 ? "tool_start" : "tool_result", tool_start_seq: 11 },
  }));
  let older = (_page: HistoryPage) => {};
  vi.mocked(api.conversationEventsPage).mockResolvedValueOnce({ ...page(calls), next_before: 11, has_more: true })
    .mockImplementation(() => new Promise(resolve => { older = resolve; }));
  render(<MantineProvider><DateTimeProvider timeZone="UTC"><Chat /></DateTimeProvider></MantineProvider>);
  await waitFor(() => expect(requests().at(-1)).toEqual({ before: 11 }));
  const viewport = screen.getByRole("region", { name: "Conversation events" });
  expect(viewport.scrollHeight).toBe(viewport.clientHeight);
  const messages: HistoryPage["events"] = Array.from({ length: 10 }, (_, index) => ({
    ...message(index + 1), placement: { anchor_seq: index + 1, anchor_kind: "text", part: "root" },
  }));
  await act(async () => older({ ...page(messages.slice(3)), next_before: 4, has_more: true }));
  expect(screen.getByText("Answer 10")).toBeTruthy();
  expect(viewport.scrollHeight).toBeGreaterThan(viewport.clientHeight);
  expect(requests().at(-1)).toEqual({ before: 4 });
  await act(async () => older({ ...page(messages.slice(0, 3)), next_before: 1 }));
  expect(screen.getByText("Answer 1")).toBeTruthy();
  await waitFor(() => expect(viewport.scrollTop + viewport.clientHeight).toBe(viewport.scrollHeight));
});

it.each([
  { count: 1, offset: 36 },
  { count: 40, offset: 20 },
])("keeps the first unread message in place before the scroll event at offset $offset", async ({ count, offset }) => {
  delayedScroll();
  const events = Array.from({ length: 40 }, (_, index) => message(31 + index));
  let older = (_page: HistoryPage) => {};
  const offsets: number[] = [];
  vi.mocked(api.conversationEventsPage).mockImplementation(async (_id, cursor) => {
    if (cursor?.after === 30) return { ...page(events.slice(0, count)), published_through: 70, next_after: 30 + count, has_more: count < 40 };
    if (cursor?.after === 31) return { ...page(events.slice(1)), published_through: 70, next_after: 70 };
    offsets.push(screen.getByRole("region", { name: "Conversation events" }).scrollTop);
    return new Promise(resolve => { older = resolve; });
  });
  render(<MantineProvider><DateTimeProvider timeZone="UTC"><Chat firstUnread={31} /></DateTimeProvider></MantineProvider>);
  await waitFor(() => expect(requests().at(-1)).toEqual({ before: 31 }));
  // With a short first page the divider is measured before seeking finishes.
  // Otherwise the first scroll still uses its estimated height of 32.
  expect(offsets).toEqual([offset]);
  const viewport = screen.getByRole("region", { name: "Conversation events" });
  await act(async () => older({ ...page([message(30)]), next_before: 30, published_through: 70, has_more: true }));
  expect(screen.getByText("Answer 30")).toBeTruthy();
  expect(48 + 72 - viewport.scrollTop).toBe(12);
  expect(requests().at(-1)).toEqual({ before: 30 });
  await act(async () => older({ ...page([message(29)]), next_before: 29, published_through: 70 }));
  expect(screen.getByText("Answer 29")).toBeTruthy();
  expect(48 + 2 * 72 - viewport.scrollTop).toBe(12);
});

it("reads newer pages one at a time and streams only from the end of the last", async () => {
  layout();
  let more = (_page: HistoryPage) => {};
  vi.mocked(api.conversationEventsPage).mockImplementation(async (_id, cursor) => {
    if (cursor?.after === 2) return { ...page([message(3)]), floor: 2, next_after: 42, has_more: true };
    return new Promise(resolve => { more = resolve; });
  });
  const receipt = await open(undefined, [], undefined, 3);
  await receipt({ firstUnread: 3, through: undefined, paused: true });
  await waitFor(() => expect(requests()).toEqual([{ after: 2 }, { after: 42 }]));
  expect(streams()).toEqual([]);
  await act(async () => more({ ...page([message(50)]), floor: 2, published_through: 60, next_after: 60 }));
  await receipt({ through: 60, paused: false });
  expect(requests()).toHaveLength(2);
  expect(streams()).toEqual(["/v1/conversations/current/events?after=60"]);
});

it("stops seeking and loads past a page hidden by a late primary filter", async () => {
  layout();
  let apply = (_settings: OwnerViewSettings) => {};
  let finish = (_page: HistoryPage) => {};
  vi.spyOn(api, "ownerViewSettings").mockReturnValueOnce(new Promise(resolve => { apply = resolve; }));
  vi.mocked(api.conversationEventsPage)
    .mockReturnValueOnce(new Promise(resolve => { finish = resolve; }))
    .mockRejectedValueOnce(new TypeError("Failed to fetch"))
    .mockResolvedValueOnce(page([{ ...message(12), role: "peer" }]));
  const receipt = await open(undefined, [], undefined, 3);
  await waitFor(() => expect(requests()).toEqual([{ after: 2 }]));
  await act(async () => apply({ revision: 1, view: {
    hidden_feed_sources: ["primary"], group_by_repository: true, session_show: "all",
  } }));
  await act(async () => finish({ ...page([message(3)]), floor: 2, next_after: 3, has_more: true }));
  await receipt({ unread: false, paused: false });
  expect(requests()).toEqual([{ after: 2 }, { after: 3 }]);
  expect(streams()).toHaveLength(0);
  fireEvent.click(screen.getByRole("button", { name: "Retry" }));
  await receipt({ through: 12, lastIndex: 0 });
  expect(streams()).toEqual(["/v1/conversations/current/events?after=12"]);
});

it("waits for Retry after a newer page failed to load", async () => {
  layout();
  let fails = true;
  vi.mocked(api.conversationEventsPage).mockImplementation(async (_id, cursor) => {
    if (cursor?.after === 2) return { ...page([message(3)]), floor: 2, next_after: 42, has_more: true };
    if (fails) throw new TypeError("Failed to fetch");
    return { ...page([message(50)]), floor: 2, next_after: 60 };
  });
  const receipt = await open(undefined, [], undefined, 3);
  const retry = await screen.findByRole("button", { name: "Retry" });
  await act(async () => { await new Promise(resolve => setTimeout(resolve, 50)); });
  expect(requests()).toHaveLength(2);
  fails = false;
  fireEvent.click(retry);
  await receipt({ through: 60 });
  expect(requests()).toEqual([{ after: 2 }, { after: 42 }, { after: 42 }]);
  expect(screen.queryByRole("button", { name: "Retry" })).toBeNull();
});

it("opens at the end when the first unread message has left the history", async () => {
  vi.mocked(api.conversationEventsPage).mockImplementation(async (_id, cursor) => cursor ? page([]) : page([answer]));
  const receipt = await open(undefined, [], undefined, 20);
  await receipt({ through: 12, paused: false });
  expect(requests()).toEqual([{ after: 19 }, undefined]);
});

it("keeps its place when another device reads the chat", async () => {
  vi.mocked(api.conversationEventsPage).mockResolvedValue({ ...page([message(8), message(12)]), floor: 7 });
  const receipt = await open(undefined, [], undefined, 8);
  await receipt({ firstUnread: 8, paused: false });
  const scroll = vi.fn();
  vi.stubGlobal("scrollTo", scroll);
  Element.prototype.scrollTo = scroll;
  await act(async () => update({ unread: undefined }));
  await receipt({ unread: false });
  expect(scroll).not.toHaveBeenCalled();
  expect(requests()).toHaveLength(1);
});

it("jumps directly to the first unread message beyond the loaded page after another device reads ahead", async () => {
  layout();
  vi.spyOn(HTMLElement.prototype, "offsetHeight", "get").mockReturnValue(72);
  const events = Array.from({ length: 40 }, (_, index) => message(31 + index));
  vi.mocked(api.conversationEventsPage)
    .mockResolvedValueOnce({ ...page(events), floor: 30, next_after: 70, published_through: 151, has_more: true })
    .mockReturnValue(new Promise(() => {}));
  const receipt = await open(undefined, [], undefined, 31);
  await receipt({ firstUnread: 31, paused: false });
  await act(async () => update({ first_unread_seq: 151 }));
  expect(requests()).toEqual([{ after: 30 }]);
  fireEvent.click(screen.getByRole("button", { name: "New messages" }));
  expect(requests()).toEqual([{ after: 30 }, { after: 150 }]);
});

it("jumps to the end past pages already read on another device", async () => {
  delayedScroll();
  const messages = (first: number) => Array.from({ length: 40 }, (_, index) => message(first + index));
  vi.mocked(api.conversationEventsPage)
    .mockResolvedValueOnce({ ...page(messages(31)), floor: 30, next_after: 70, published_through: 150, has_more: true })
    .mockResolvedValueOnce({ ...page(messages(71)), floor: 30, next_after: 110, published_through: 150, has_more: true })
    .mockResolvedValueOnce({ ...page(messages(111)), floor: 30, next_before: 111, next_after: 150, published_through: 150 });
  const receipt = await open(undefined, [], undefined, 31);
  await receipt({ firstUnread: 31, paused: false });
  await act(async () => update({ unread: undefined }));
  await receipt({ firstUnread: undefined, unread: false });
  const viewport = screen.getByRole("region", { name: "Conversation events" });
  fireEvent.scroll(viewport, { target: { scrollTop: 40 * 72 - viewport.clientHeight - 100 } });
  await screen.findByText("Answer 71");
  expect(requests()).toEqual([{ after: 30 }, { after: 70 }]);
  fireEvent.click(screen.getByRole("button", { name: "Jump to latest" }));
  await receipt({ through: 150, paused: false });
  expect(requests()).toEqual([{ after: 30 }, { after: 70 }, undefined]);
});

it("shows New messages and jumps to the end when the peer writes while the owner is above", async () => {
  const height = delayedScroll().mockReturnValue(12 * 72);
  vi.mocked(api.conversationSnapshot).mockResolvedValue({ conversation: {
    id: "current", session_id: "sandbox", status: "stopped", state_seq: 1, participants: [
      { role: "primary", agent: { kind: "codex" }, generation: 1 },
      { role: "peer", agent: { kind: "claude" }, generation: 1 },
    ],
  } });
  vi.mocked(api.conversationEventsPage).mockResolvedValueOnce(page(Array.from({ length: 12 }, (_, i) => message(i + 1))));
  const receipt = await open();
  await receipt({ through: 12, paused: false });
  const viewport = screen.getByRole("region", { name: "Conversation events" });
  fireEvent.scroll(viewport);
  fireEvent.scroll(viewport, { target: { scrollTop: 0 } });
  expect(screen.getByRole("button", { name: "Jump to latest" })).toBeTruthy();

  height.mockReturnValue(13 * 72);
  vi.mocked(api.conversationEventsPage).mockResolvedValueOnce({
    ...page([{ ...message(13), role: "peer" }]), next_after: 13, published_through: 13,
  });
  await act(async () => { stream.dispatchEvent(new Event("conversation")); });
  await receipt({ through: 13 });
  fireEvent.click(screen.getByRole("button", { name: "New messages" }));
  expect(viewport.scrollTop + viewport.clientHeight).toBe(viewport.scrollHeight);
  fireEvent.scroll(viewport);
  fireEvent.scroll(viewport, { target: { scrollTop: 0 } });
  expect(screen.getByRole("button", { name: "Jump to latest" })).toBeTruthy();
});

it("clears both pending page loads when access resumes", async () => {
  vi.mocked(api.conversationEventsPage)
    .mockResolvedValueOnce({ ...page([answer]), has_more: true })
    .mockReturnValue(new Promise(() => {}));
  const { result } = renderHook(() => useConversationHistory("current", true, 12));
  await waitFor(() => expect(result.current.newer).toBe(true));
  act(() => {
    result.current.loadNewer();
    result.current.loadOlder();
  });
  expect(result.current).toMatchObject({ loadingNewer: true, loadingOlder: true });
  await act(async () => confirmAccessReady());
  expect(result.current).toMatchObject({ loadingNewer: false, loadingOlder: false, newer: true });
  expect(requests()).toEqual([{ after: 11 }, { after: 12 }, { before: 12 }]);
});

it("lets the last of two places win, whatever becomes of the first", async () => {
  vi.mocked(api.conversationEventsPage).mockResolvedValue(page([answer]));
  const { result } = renderHook(() => useConversationHistory("current", true));
  await waitFor(() => expect(result.current.history).toBeDefined());
  let fail = (_reason: unknown) => {};
  let finish = (_page: HistoryPage) => {};
  vi.mocked(api.conversationEventsPage)
    .mockReturnValueOnce(new Promise((_, reject) => { fail = reject; }))
    .mockReturnValueOnce(new Promise(resolve => { finish = resolve; }));
  const first = result.current.open(3);
  const second = result.current.open(8);
  await act(async () => fail(new TypeError("Failed to fetch")));
  await act(async () => finish({ ...page([message(8)]), floor: 7 }));
  expect(await first).toBeUndefined();
  expect(await second).toBe(true);
  expect(result.current.openedAt).toBe(8);
  expect(result.current.history?.events.map(event => event.seq)).toEqual([8]);
});

it("keeps the chat as it was when another place could not be loaded", async () => {
  vi.mocked(api.conversationEventsPage).mockResolvedValue(page([answer]));
  const { result } = renderHook(() => useConversationHistory("current", true));
  await waitFor(() => expect(streams()).toHaveLength(1));
  vi.mocked(api.conversationEventsPage).mockRejectedValueOnce(new TypeError("Failed to fetch"));
  await act(async () => { expect(await result.current.open(3)).toBe(false); });
  expect(result.current.history?.events.map(event => event.seq)).toEqual([12]);
  expect(streams()).toHaveLength(1);
});
