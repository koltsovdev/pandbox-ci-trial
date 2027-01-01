// @vitest-environment jsdom
import { MantineProvider } from "@mantine/core";
import { act, cleanup, fireEvent, render } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { DateTimeProvider } from "../../ui/DateTime";
import type { HistoryEvent } from "./types";
import type { HistorySource } from "./messageFilterCategories";
import { diagnoseConnection } from "../../connectionDiagnostics";
import { openedAgain } from "../unread/unread";
import { ConversationFeed } from "./ConversationFeed";

vi.mock("../../connectionDiagnostics", async importOriginal => ({
  ...await importOriginal<typeof import("../../connectionDiagnostics")>(), diagnoseConnection: vi.fn(),
}));
beforeEach(() => { vi.mocked(diagnoseConnection).mockClear(); });
afterEach(() => { cleanup(); vi.useRealTimers(); vi.restoreAllMocks(); vi.unstubAllGlobals(); });

// jsdom has no layout. The viewport has its size before the feed mounts, so
// the virtualizer reads it once and no resize or scroll follow is simulated.
function sizeViewport(height: number) {
  vi.spyOn(Element.prototype, "clientHeight", "get").mockImplementation(function (this: Element) {
    return this.getAttribute("aria-label") === "Conversation events" ? height : 0;
  });
}

it("keeps one line without a clock until the browser catches up", () => {
  vi.useFakeTimers({ now: Date.parse("2026-10-25T00:30:04Z") });
  sizeViewport(500);
  const history = {
    pages: 1, floor: 0, before: 1, older: false, anchors: [],
    events: [{ conversation_id: "room", seq: 1, role: "primary" as const, at: "2026-10-25T00:30:00Z",
      type: "agent.turn", turn_id: "turn", data: { phase: "started" } }],
  };
  const feed = (flags = {}) => <ConversationFeed active sandbox="sandbox" conversationID="room"
    state={{ history, ...flags, loadOlder: vi.fn(), loadNewer: vi.fn(), open: vi.fn(), retryForward: vi.fn(), retryInitial: vi.fn() }}
    hidden={new Set()} composerOverlay={null} />;
  const view = render(feed());
  const line = view.container.querySelector(".history-live");
  expect(line?.textContent).toBe("Thinking0:04");
  for (const flags of [{ reconnecting: true }, { streamClosed: true }, { forwardError: true }]) {
    view.rerender(feed(flags));
    expect(view.container.querySelector(".history-live")).toBe(line);
    expect(line?.textContent).toBe("Reconnecting");
    view.rerender(feed());
    expect(line?.textContent).toBe("Thinking0:04");
  }
});

it("shows a browser reconnect without an agent warning in the open list", () => {
  sizeViewport(500);
  const history = {
    pages: 1, floor: 0, before: 1, older: false, anchors: [], through: 1,
    events: [{ conversation_id: "room", seq: 1, role: "primary" as const, at: "2026-10-25T00:30:00Z",
      type: "agent.tool", turn_id: "turn", data: { phase: "started", name: "Bash", input: "make" },
      placement: { anchor_seq: 1, anchor_kind: "working" as const, part: "tool_start" as const } }],
  };
  const { container } = render(<ConversationFeed active sandbox="sandbox" conversationID="room"
    state={{ history, reconnecting: true, loadOlder: vi.fn(), loadNewer: vi.fn(), open: vi.fn(), retryForward: vi.fn(), retryInitial: vi.fn() }}
    hidden={new Set()} composerOverlay={null} />);
  const details = container.querySelector("details")!;
  act(() => {
    details.open = true;
    details.dispatchEvent(new Event("toggle"));
  });
  expect(details.textContent).not.toContain("Connection to the agent lost");
  expect(details.querySelector(".history-card-status")?.textContent).toBe("Bash · reconnecting");
  expect(details.querySelector(".history-tool-card")?.hasAttribute("data-tone")).toBe(false);
});

it("observes a settled short feed once, without fetching or logging the post", async () => {
  vi.useFakeTimers();
  sizeViewport(500);
  const loadOlder = vi.fn();
  const history = {
    pages: 1, floor: 10, before: 11, older: false, anchors: [],
    events: [{
      conversation_id: "room", seq: 11, role: "primary" as const, at: "2026-10-25T00:30:00Z",
      generation: 1, execution_id: "a", turn_id: "turn", type: "agent.text", data: { text: "PRIVATE" },
      placement: { part: "continuation" as const, child_part: "text" as const },
    }],
  };
  const feed = (loadingOlder: boolean) => <ConversationFeed active sandbox="sandbox" conversationID="room"
    state={{ history, loadingOlder, loadOlder, loadNewer: vi.fn(), open: vi.fn(), retryForward: vi.fn(), retryInitial: vi.fn() }}
    hidden={new Set()} composerOverlay={null} />;
  const view = render(feed(true));
  await act(async () => { await vi.advanceTimersByTimeAsync(800); });
  expect(diagnoseConnection).not.toHaveBeenCalled();
  view.rerender(feed(false));
  await act(async () => { await vi.advanceTimersByTimeAsync(800); });
  expect(diagnoseConnection).toHaveBeenCalledTimes(1);
  expect(diagnoseConnection).toHaveBeenCalledWith("history_settled", {
    sandbox_id: "sandbox", conversation_id: "room", history_pages: 1, history_posts: 1,
    history_before: 11, history_floor: 10, history_older: false, history_first_continuation: true,
    history_button: false, history_reason: "no_older", history_fills: false,
  });
  expect(loadOlder).not.toHaveBeenCalled();
});

const place = { conversation_id: "room", at: "2026-12-01T12:00:00Z", role: "primary" } as const;
const question = { ...place, seq: 1, type: "user.question", data: {
  question_id: 2, question: "Which?", phase: "answered", message_id: "a", choice: 1, choice_label: "First", answer: "Thanks",
} };
const answer = { ...place, seq: 3, type: "user.input", data: {
  question_id: 2, from_web: true, message_id: "a", text: "Do not poll.", card: { kind: "question", text: "Which?" },
  decision: { type: "choice", choice: 1, choice_label: "First", comment: "Thanks" },
} };
const thinking = { ...place, seq: 2, type: "agent.turn", turn_id: "turn", data: { phase: "started" } };

function answerFeed(events: HistoryEvent[], hidden: HistorySource[] = [], before = 1, loadOlder = vi.fn()) {
  const history = { pages: 1, floor: 0, before, older: before > 1, anchors: [], events };
  return <MantineProvider env="test"><DateTimeProvider timeZone="UTC"><ConversationFeed active sandbox="sandbox" conversationID="room"
    state={{ history, loadOlder, loadNewer: vi.fn(), open: vi.fn(), retryForward: vi.fn(), retryInitial: vi.fn() }}
    hidden={new Set(hidden)} composerOverlay={null} /></DateTimeProvider></MantineProvider>;
}

function answerViewport() {
  sizeViewport(600);
  vi.stubGlobal("matchMedia", () => ({ matches: false, addEventListener: vi.fn(), removeEventListener: vi.fn() }));
}

it("clears a failed jump to an earlier message when pagination reaches it", async () => {
  answerViewport();
  const open = vi.fn().mockResolvedValue(false);
  const feed = (before: number) => {
    const events = Array.from({ length: 4 - before }, (_, index) => ({
      ...place, seq: before + index, type: "agent.text", data: { text: "A reply" },
    }));
    const history = { pages: 1, before, older: before > 1, floor: 0, anchors: [], events };
    return <ConversationFeed active sandbox="sandbox" conversationID="room" unread firstUnread={1}
      state={{ history, loadOlder: vi.fn(), loadNewer: vi.fn(), open, retryForward: vi.fn(), retryInitial: vi.fn() }}
      hidden={new Set()} composerOverlay={null} />;
  };
  const view = render(feed(3));
  await act(async () => openedAgain.tell("sandbox"));
  expect(open).toHaveBeenCalledWith(1);
  expect(view.getByRole("alert").textContent).toContain("Could not jump to the first unread message.");
  view.rerender(feed(2));
  expect(view.getByRole("button", { name: "Retry" })).toBeTruthy();
  view.rerender(feed(1));
  expect(view.queryByRole("alert")).toBeNull();
  expect(open).toHaveBeenCalledTimes(1);
});

it("pairs visible neighbors across temporary Thinking but not text, calls or days", () => {
  answerViewport();
  const view = render(answerFeed([question, thinking, answer]));
  const heading = () => view.container.querySelector(".answer-question")?.textContent;
  expect(view.container.querySelector(".history-live")).toBeTruthy();
  expect(heading()).toBe("#2");
  expect(view.container.querySelector(".question-decision, .question-comment")).toBeNull();
  const text = { ...place, seq: 2, role: "peer" as const, type: "agent.text", data: { text: "A reply" } };
  view.rerender(answerFeed([question, text, answer]));
  expect(heading()).toBe("#2Which?");
  expect(view.getByText("1. First")).toBeTruthy();
  view.rerender(answerFeed([question, text, answer], ["peer"]));
  expect(heading()).toBe("#2");
  const call = { ...thinking, type: "agent.tool", data: { phase: "started", name: "Bash" },
    placement: { anchor_seq: 2, anchor_kind: "working" as const, part: "tool_start" as const } };
  view.rerender(answerFeed([question, call, answer]));
  expect(view.container.querySelector(".history-live")).toBeTruthy();
  expect(heading()).toBe("#2Which?");
  view.rerender(answerFeed([question, { ...answer, at: "2026-12-02T12:00:00Z" }]));
  expect(heading()).toBe("#2Which?");
  view.rerender(answerFeed([question, { ...answer, data: { ...answer.data, message_id: "other" } }]));
  expect(heading()).toBe("#2Which?");
});

it("restores the question's decision after an edit, even after delivery", () => {
  answerViewport();
  const view = render(answerFeed([question, answer]));
  expect(view.queryByText("1. First")).toBeNull();
  view.rerender(answerFeed([question, answer,
    { ...place, seq: 4, type: "message.edited", data: { message_id: "a", text: "Edited words" } },
    { ...place, seq: 5, type: "message.delivered", data: { message_id: "a" } },
  ]));
  for (const text of ["1. First", "Thanks", "Edited words", "Your answer from Questions"]) expect(view.getByText(text)).toBeTruthy();
  expect(view.queryByText("Show original")).toBeNull();
  expect(view.container.querySelector(".answer-cell")).toBeNull();
});

it("keeps the original outside the scrolling rows and restores focus even if the row leaves", async () => {
  answerViewport();
  const view = render(answerFeed([question, answer]));
  const button = view.getByText("Show original");
  const viewport = view.getByRole("region", { name: "Conversation events" });
  for (const remove of [false, true]) {
    fireEvent.click(button);
    if (remove) view.rerender(answerFeed([question, answer], ["input"]));
    expect(view.getByText("Do not poll.")).toBeTruthy();
    await act(async () => { fireEvent.click(view.getByRole("button", { name: "Close" })); });
    expect(document.activeElement).toBe(remove ? viewport : button);
  }
});

it("does not resume loading earlier pages when scrolling the original", () => {
  answerViewport();
  const load = vi.fn();
  const page = (before: number) => answerFeed([{ ...answer, seq: 20 }], [], before, load);
  const view = render(page(20));
  for (let before = 19; before >= 12; before--) view.rerender(page(before));
  expect(view.getByText("Load earlier messages")).toBeTruthy();
  fireEvent.click(view.getByText("Show original"));
  load.mockClear();
  fireEvent.wheel(view.getByText("Do not poll."), { deltaY: -80 });
  expect(load).not.toHaveBeenCalled();
  fireEvent.wheel(view.getByRole("region", { name: "Conversation events", hidden: true }), { deltaY: -80 });
  expect(load).toHaveBeenCalled();
});

it("keeps the closing reason and the update original in a merge conversation", () => {
  answerViewport();
  const card = { kind: "merge_request", reference: 4, text: "Retry" };
  const request = { ...question, data: { question_id: 2, question: "Retry", merge_url: "https://gitlab.example/team/api/4",
    phase: "closed", close_reason: "No longer needed" } };
  const decision = { ...answer, data: { ...answer.data, card, decision: { type: "close" } } };
  const view = render(answerFeed([request, decision]));
  expect(view.getByText("No longer needed")).toBeTruthy();
  expect(view.queryByText("Retry", { selector: ".answer-question > span" })).toBeNull();
  view.rerender(answerFeed([request, { ...answer, data: { question_id: 2, from_web: false, card, update: { type: "closed" }, text: "Closed elsewhere" } }]));
  expect(view.getByText("MR 4 · Closed on GitLab")).toBeTruthy();
  fireEvent.click(view.getByText("Show original"));
  expect(view.getByRole("dialog", { name: "Update from Pandbox" }).textContent).toContain("Closed elsewhere");
});

it("keeps the answer expanded when its row returns and renders the owner's links", () => {
  answerViewport();
  vi.spyOn(HTMLElement.prototype, "offsetHeight", "get").mockImplementation(function (this: HTMLElement) {
    return this.classList.contains("ui-expandable-body") ? 900 : 0;
  });
  const decision = { type: "own", comment: "[The report](https://example.org/report)" };
  const events = [{ ...answer, data: { ...answer.data, decision } }];
  const view = render(answerFeed(events));
  expect(view.getByRole("link", { name: "The report" }).getAttribute("href")).toBe("https://example.org/report");
  fireEvent.click(view.getByRole("button", { name: "Expand" }));
  view.rerender(answerFeed(events, ["input"]));
  expect(view.queryByText("The report")).toBeNull();
  view.rerender(answerFeed(events));
  expect(view.getByRole("button", { name: "Collapse" }).getAttribute("aria-expanded")).toBe("true");
});
