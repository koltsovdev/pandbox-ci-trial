// @vitest-environment jsdom
import { act, cleanup, render } from "@testing-library/react";
import { useRef } from "react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { api, APIError } from "../../api";
import { mergePage } from "../conversationHistory/useConversationHistory";
import type { HistoryPage } from "../conversationHistory/types";
import { watched } from "./unread";
import { useReadReceipt } from "./useReadReceipt";

// jsdom has no layout: a 500 px feed, a composer over its last 100 px, and
// the bottom edge of the last row where each test puts it.
const inset = 100;
let endAt: number;
let height: number;
let focused: boolean;
let visibility: DocumentVisibilityState;
let covered: boolean;
let rooms = 0;
let room: string;
const read = vi.spyOn(api, "markConversationRead");
const rect = (top: number, bottom: number) => ({ top, bottom, left: 0, width: 400 }) as DOMRect;

beforeEach(() => {
  vi.useFakeTimers();
  endAt = 390;
  height = 40;
  focused = true;
  visibility = "visible";
  covered = false;
  room = `room-${++rooms}`;
  read.mockReset().mockResolvedValue(undefined);
  vi.spyOn(document, "hasFocus").mockImplementation(() => focused);
  vi.spyOn(document, "visibilityState", "get").mockImplementation(() => visibility);
  vi.spyOn(Element.prototype, "getBoundingClientRect").mockImplementation(function (this: Element) {
    return this.tagName === "LI" ? rect(endAt - height, endAt) : rect(0, 500);
  });
  document.elementFromPoint = () => covered ? document.body : document.querySelector("li");
});
afterEach(() => {
  cleanup();
  vi.useRealTimers();
});

type Options = { id?: string; through?: number | null; unread?: boolean; lastIndex?: number };
function Feed({ id = room, through = 7, unread = true, lastIndex = 0 }: Options) {
  const viewport = useRef<HTMLDivElement>(null);
  useReadReceipt({ conversationID: id, sandbox: "sandbox", viewport, unread, through: through ?? undefined, lastIndex, inset });
  return <div ref={viewport}><ol><li data-index="0">Answer</li></ol></div>;
}
// The feed is keyed by its conversation, as in ConversationFeed.
const feed = (options: Options = {}) => <Feed key={options.id ?? room} {...options} />;
const wait = (ms: number) => act(async () => { await vi.advanceTimersByTimeAsync(ms); });
const tell = (type: "focus" | "blur") => act(async () => {
  focused = type === "focus";
  window.dispatchEvent(new Event(type));
});

it("confirms the position whose end stayed on screen for half a second, once", async () => {
  render(feed());
  expect(watched.get()).toBe("sandbox");
  await wait(450);
  expect(read).not.toHaveBeenCalled();
  await wait(100);
  expect(read).toHaveBeenCalledExactlyOnceWith(room, 7);
  await wait(5000);
  expect(read).toHaveBeenCalledOnce();
});

it("does nothing without unread messages, on any server", async () => {
  render(feed({ unread: false }));
  await wait(2000);
  expect(vi.getTimerCount()).toBe(0);
  expect(watched.get()).toBeUndefined();
  expect(read).not.toHaveBeenCalled();
});

it.each(["hidden", "unfocused"])("sends nothing and keeps no timer in a %s window", async kind => {
  if (kind === "hidden") visibility = "hidden";
  else focused = false;
  render(feed());
  await wait(2000);
  expect(vi.getTimerCount()).toBe(0);
  expect(watched.get()).toBeUndefined();
  expect(read).not.toHaveBeenCalled();
  visibility = "visible";
  await tell("focus");
  await wait(600);
  expect(read).toHaveBeenCalledExactlyOnceWith(room, 7);
});

it("starts the half second again after the window loses focus", async () => {
  render(feed());
  await wait(400);
  await tell("blur");
  expect(watched.get()).toBeUndefined();
  await tell("focus");
  await wait(400);
  expect(read).not.toHaveBeenCalled();
  await wait(200);
  expect(read).toHaveBeenCalledOnce();
});

it("accepts the end of a scroll position rounded to whole pixels", async () => {
  endAt = 401.2;
  render(feed());
  await wait(600);
  expect(read).toHaveBeenCalledOnce();
});

it.each([-20, 403, 440, 900])("sends nothing while the last saved row ends at %s px, off the screen", async bottom => {
  endAt = bottom;
  render(feed());
  await wait(2000);
  expect(watched.get()).toBeUndefined();
  expect(read).not.toHaveBeenCalled();
});

it("sends nothing while only the padding of a long last row is in view", async () => {
  height = 300;
  endAt = 5;
  render(feed());
  await wait(2000);
  expect(watched.get()).toBeUndefined();
  expect(read).not.toHaveBeenCalled();
});

it("accepts a low row that is whole at the top edge", async () => {
  height = 24;
  endAt = 24;
  render(feed());
  await wait(600);
  expect(read).toHaveBeenCalledOnce();
});

it("waits for the last row to be rendered", async () => {
  render(feed({ lastIndex: 1 }));
  await wait(2000);
  expect(read).not.toHaveBeenCalled();
});

it("sends nothing when an image moves the end away before the half second is over", async () => {
  render(feed());
  await wait(300);
  endAt = 620;
  await wait(2000);
  expect(read).not.toHaveBeenCalled();
});

it("waits until a window over the feed closes", async () => {
  covered = true;
  render(feed());
  await wait(2000);
  expect(read).not.toHaveBeenCalled();
  covered = false;
  await wait(800);
  expect(read).toHaveBeenCalledOnce();
});

it("sends nothing behind the open session list", async () => {
  const view = render(<main inert>{feed()}</main>);
  await wait(2000);
  expect(read).not.toHaveBeenCalled();
  view.rerender(<main>{feed()}</main>);
  await wait(800);
  expect(read).toHaveBeenCalledOnce();
});

it("confirms a busy chat without waiting for it to pause", async () => {
  const view = render(feed());
  for (let through = 8; through <= 14; through++) {
    await wait(100);
    view.rerender(feed({ through }));
  }
  expect(read).toHaveBeenCalledExactlyOnceWith(room, 7);
  await wait(1000);
  expect(read).toHaveBeenLastCalledWith(room, 14);
  expect(read).toHaveBeenCalledTimes(2);
});

it("sends nothing while newer pages are still loading", async () => {
  const view = render(feed());
  expect(watched.get()).toBe("sandbox");
  view.rerender(feed({ through: null }));
  await wait(2000);
  // The list shows the count again: this is not the end of the chat.
  expect(watched.get()).toBeUndefined();
  expect(read).not.toHaveBeenCalled();
});

it("does not confirm a chat left before the half second is over", async () => {
  const view = render(feed());
  await wait(400);
  view.rerender(feed({ id: `${room}-next`, through: 3 }));
  await wait(2000);
  expect(read).toHaveBeenCalledExactlyOnceWith(`${room}-next`, 3);
});

it("keeps the confirmed position when the chat opens again", async () => {
  const view = render(feed());
  await wait(600);
  view.unmount();
  render(feed());
  await wait(2000);
  expect(read).toHaveBeenCalledOnce();
  cleanup();
  render(feed({ through: 9 }));
  await wait(600);
  expect(read).toHaveBeenLastCalledWith(room, 9);
});

it("confirms growth even when the session list still shows 99+", async () => {
  const view = render(feed());
  await wait(600);
  view.rerender(feed({ through: 250 }));
  await wait(800);
  expect(read.mock.calls).toEqual([[room, 7], [room, 250]]);
});

it("tries again after a network error only when the chat is shown again", async () => {
  read.mockRejectedValueOnce(new TypeError("Failed to fetch"));
  render(feed());
  await wait(10_000);
  expect(read).toHaveBeenCalledOnce();
  await tell("blur");
  await tell("focus");
  await wait(600);
  expect(read.mock.calls).toEqual([[room, 7], [room, 7]]);
});

it("tries a newer position after a network error without leaving the chat", async () => {
  read.mockRejectedValueOnce(new TypeError("Failed to fetch"));
  const view = render(feed());
  await wait(5000);
  expect(read).toHaveBeenCalledOnce();
  view.rerender(feed({ through: 8 }));
  await wait(800);
  expect(read.mock.calls).toEqual([[room, 7], [room, 8]]);
});

it.each<[string, Options]>([
  ["the end was unknown for a while", { through: null }],
  ["the primary agent was hidden for a while", { unread: false }],
])("tries the same position again after an error once %s", async (_name, away) => {
  read.mockRejectedValueOnce(new TypeError("Failed to fetch"));
  const view = render(feed());
  await wait(5000);
  expect(read).toHaveBeenCalledOnce();
  view.rerender(feed(away));
  await wait(300);
  view.rerender(feed());
  await wait(800);
  expect(read.mock.calls).toEqual([[room, 7], [room, 7]]);
});

it("tries again when the request failed after the window lost focus", async () => {
  let fail = (_reason: unknown) => {};
  read.mockImplementationOnce(() => new Promise<void>((_, reject) => { fail = reject; }));
  render(feed());
  await wait(600);
  await tell("blur");
  await act(async () => fail(new TypeError("Failed to fetch")));
  await tell("focus");
  await wait(600);
  expect(read.mock.calls).toEqual([[room, 7], [room, 7]]);
});

it("tries again when the request fails only after the window is back", async () => {
  let fail = (_reason: unknown) => {};
  read.mockImplementationOnce(() => new Promise<void>((_, reject) => { fail = reject; }));
  render(feed());
  await wait(600);
  await tell("blur");
  await tell("focus");
  await act(async () => fail(new TypeError("Failed to fetch")));
  await wait(800);
  expect(read.mock.calls).toEqual([[room, 7], [room, 7]]);
});

it("keeps the full half second when two window events come together", async () => {
  focused = false;
  render(feed());
  focused = true;
  await act(async () => {
    document.dispatchEvent(new Event("visibilitychange"));
    window.dispatchEvent(new Event("focus"));
  });
  await wait(490);
  expect(read).not.toHaveBeenCalled();
  await wait(60);
  expect(read).toHaveBeenCalledOnce();
});

it.each([400, 404])("does not repeat a request refused with %s until the chat opens again", async status => {
  const log = vi.spyOn(console, "error").mockImplementation(() => {});
  read.mockRejectedValueOnce(new APIError({ status, body: {}, message: "refused" }));
  const view = render(feed());
  await wait(600);
  await tell("blur");
  await tell("focus");
  await wait(10_000);
  expect(read).toHaveBeenCalledOnce();
  expect(log).not.toHaveBeenCalled();
  view.unmount();
  render(feed());
  await wait(600);
  expect(read).toHaveBeenCalledTimes(2);
});

it("sends nothing after another tab has confirmed the chat first", async () => {
  const view = render(feed());
  await wait(400);
  view.rerender(feed({ unread: false }));
  await wait(2000);
  expect(vi.getTimerCount()).toBe(0);
  expect(read).not.toHaveBeenCalled();
});

it("sends one request at a time", async () => {
  let finish = () => {};
  read.mockImplementationOnce(() => new Promise<void>(resolve => { finish = resolve; }));
  const view = render(feed());
  await wait(600);
  view.rerender(feed({ through: 8 }));
  await wait(3000);
  expect(read).toHaveBeenCalledOnce();
  await act(async () => finish());
  await wait(800);
  expect(read).toHaveBeenLastCalledWith(room, 8);
});

// The end of each message on screen, by its `seq`. The row itself ends at `endAt`.
let messages: Record<number, number>;
type Chat = { paused?: boolean; onRead?: (through: number) => void };
function Messages({ paused, onRead }: Chat) {
  const viewport = useRef<HTMLDivElement>(null);
  useReadReceipt({ conversationID: room, sandbox: "sandbox", viewport, unread: true, through: 12, lastIndex: 0, inset, firstUnread: 3, paused, onRead });
  return <div ref={viewport} data-testid="feed"><ol><li data-index="0">
    {Object.keys(messages).map(seq => <p key={seq} data-message-seq={seq} />)}
  </li></ol></div>;
}
function show(chat: Chat = {}) {
  vi.spyOn(Element.prototype, "getBoundingClientRect").mockImplementation(function (this: Element) {
    const seq = this.getAttribute("data-message-seq");
    const bottom = seq ? messages[Number(seq)] : endAt;
    return seq || this.tagName === "LI" ? rect(bottom - height, bottom) : rect(0, 500);
  });
  return render(<Messages {...chat} />);
}

it("confirms the last message whose end is on screen, not the calls below it", async () => {
  messages = { 3: 100, 5: 300, 9: 460 };
  endAt = 900;
  const onRead = vi.fn();
  show({ onRead });
  await wait(600);
  expect(read).toHaveBeenCalledExactlyOnceWith(room, 5);
  expect(onRead).toHaveBeenCalledExactlyOnceWith(5);
  // More of the chat is below: the list keeps its count.
  expect(watched.get()).toBeUndefined();
});

it("does not take the end of the chat for its messages", async () => {
  messages = { 3: -300 };
  show();
  await wait(2000);
  expect(watched.get()).toBe("sandbox");
  expect(read).not.toHaveBeenCalled();
});

it("sends nothing above the first unread message or while the chat looks for its place", async () => {
  messages = { 2: 200 };
  const view = show();
  await wait(2000);
  messages = { 2: 200, 3: 300 };
  view.rerender(<Messages paused />);
  await wait(2000);
  expect(read).not.toHaveBeenCalled();
  view.rerender(<Messages />);
  await wait(800);
  expect(read).toHaveBeenCalledExactlyOnceWith(room, 3);
});

it("counts the half second from the end of scrolling", async () => {
  messages = { 3: 300 };
  endAt = 900;
  const view = show();
  for (let top = 10; top <= 60; top += 10) {
    view.getByTestId("feed").scrollTop = top;
    await wait(250);
  }
  expect(read).not.toHaveBeenCalled();
  await wait(750);
  expect(read).toHaveBeenCalledExactlyOnceWith(room, 3);
});

it("only moves forward", async () => {
  messages = { 3: 100, 5: 300 };
  endAt = 900;
  show();
  await wait(600);
  messages = { 3: 300, 5: 700 };
  await wait(2000);
  expect(read).toHaveBeenCalledExactlyOnceWith(room, 5);
});

it("takes the position only from pages without a gap up to the end", () => {
  const page = (values: Partial<HistoryPage>): HistoryPage => ({
    events: [], floor: 0, published_through: 0, next_before: 0, next_after: 0, has_more: false, ...values,
  });
  const first = mergePage(undefined, page({ published_through: 40, next_before: 20, has_more: true }), true);
  expect(first.through).toBe(40);
  // An older page is read later and already knows a newer end.
  const older = mergePage(first, page({ published_through: 55, next_before: 5 }), true);
  expect(older.through).toBe(40);
  const partial = mergePage(older, page({ published_through: 90, next_after: 60, has_more: true }), false);
  expect(partial.through).toBeUndefined();
  expect(mergePage(partial, page({ published_through: 95, next_after: 90 }), false).through).toBe(90);
});
