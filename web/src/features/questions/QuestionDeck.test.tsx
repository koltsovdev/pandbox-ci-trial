// @vitest-environment jsdom
import "@testing-library/jest-dom/vitest";
import { act, cleanup, createEvent, fireEvent, screen } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { api } from "../../api";
import { harness } from "../voice/voice.test.fixtures";
import { selectThumbnailAction, thumbnailActionProperty } from "./QuestionGallery";
import { card, closedOf, drafts, front, later, limit, listOf, refusal, renderQuestions, wait } from "./questions.test.fixtures";

const field = () => card().getByLabelText("Your own answer");
const key = (key: string, target: Element | Window = window) => fireEvent.keyDown(target, { key });
const undoButton = () => screen.queryByRole("button", { name: /^Undo/ });

/** jsdom has no layout: the text of a card is `hidden` pixels taller than its place, and Yes and No fit. */
let hidden = 0;
beforeEach(() => {
  hidden = 0;
  vi.spyOn(Element.prototype, "clientHeight", "get").mockReturnValue(100);
  vi.spyOn(Element.prototype, "scrollHeight", "get").mockImplementation(function (this: Element) {
    return this.matches("[data-sides]") ? 100 : 100 + hidden;
  });
});
afterEach(() => {
  cleanup();
  vi.useRealTimers();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

function drag(dx: number, dy: number, on: Element = screen.getByText(/The API|Nine of/, { selector: "article:not([inert]) p" })) {
  const touch = (x: number, y: number) => ({ clientX: x, clientY: y }) as Touch;
  fireEvent.touchStart(on, { touches: [touch(200, 300)] });
  const moved = [.3, 1].map(part => fireEvent.touchMove(on, { touches: [touch(200 + dx * part, 300 + dy * part)] }));
  fireEvent.touchEnd(on, { changedTouches: [touch(200 + dx, 300 + dy)] });
  // An event whose default was not prevented was left to the browser.
  return { native: moved.every(Boolean) };
}
function wheel(deltaY: number, on: Element = front().querySelector(".deck-body")!) {
  const event = createEvent.wheel(on, { deltaY });
  // The time of the test, and not of jsdom.
  Object.defineProperty(event, "timeStamp", { value: Date.now() });
  return fireEvent(on, event);
}
const pause = () => wait(400);

const images = ["Draft list", "Published list"].map((caption, index) => ({
  caption, type: "image/gif" as const, width: 480, height: index ? 1200 : 320, size: 6,
}));

it("loads only the front question, selects a thumbnail and opens its caption in the viewer", async () => {
  const read = vi.spyOn(api, "questionImage").mockResolvedValue(new Blob(["GIF89a"]));
  const { ready } = renderQuestions({ open: [limit, { ...drafts, images }, { ...later, images }] });
  await ready();
  expect(read).not.toHaveBeenCalled();
  key("ArrowDown");
  await pause();
  expect(front().style.getPropertyValue("--deck-width")).toBe("70rem");
  expect(read.mock.calls.map(([id, number, index]) => [id, number, index])).toEqual([["c1", 18, 0], ["c1", 18, 1]]);
  const tall = card().getByRole("button", { name: "Published list" });
  expect(tall.querySelector("img")).toHaveAttribute("data-tall");
  // jsdom does not apply the wide card's container query.
  front().querySelector<HTMLElement>(".question-gallery")!.style.setProperty(thumbnailActionProperty, selectThumbnailAction);
  fireEvent.click(tall);
  expect(card().getByRole("button", { name: "Open Published list" }).querySelector("img")).not.toHaveAttribute("data-tall");
  expect(card().getByText("2 / 2")).toBeVisible();
  fireEvent.click(card().getByRole("button", { name: "Open Published list" }));
  expect(screen.getByRole("dialog", { name: "Published list" })).toBeVisible();
  expect(screen.getByRole("img", { name: "Published list" })).toBeVisible();
  expect(read).toHaveBeenCalledTimes(2);
});

it("keeps an image available for download when the browser cannot decode it", async () => {
  const read = vi.spyOn(api, "questionImage").mockResolvedValue(new Blob(["GIF89a"]));
  const { ready } = renderQuestions({ open: [{ ...drafts, images: images.slice(0, 1) }] });
  await ready();
  await pause();
  const opener = card().getByRole("button", { name: "Open Draft list" });
  fireEvent.error(opener.querySelector("img")!);
  expect(opener).toBeEnabled();
  expect(opener).toHaveTextContent("No preview");
  fireEvent.click(opener);
  expect(screen.getByRole("dialog", { name: "Draft list" })).toBeVisible();
  expect(screen.getByRole("button", { name: "Download Draft list" })).toBeEnabled();
  expect(read).toHaveBeenCalledOnce();
});

it("retries a failed picture and keeps focus in the gallery when the opener disappears", async () => {
  vi.spyOn(api, "questionImage").mockRejectedValueOnce(refusal(503, "unavailable")).mockResolvedValue(new Blob(["GIF89a"]));
  const { ready } = renderQuestions({ open: [{ ...drafts, images: images.slice(0, 1) }] });
  await ready();
  const gallery = front().querySelector("[data-question-gallery]")!;
  expect(card().getByRole("alert")).toHaveTextContent("Couldn’t load this image");
  expect(gallery.querySelector("svg")).toBeNull();
  fireEvent.click(card().getByRole("button", { name: "Retry" }));
  await pause();
  expect(gallery).toHaveFocus();
  const opener = card().getByRole("button", { name: "Open Draft list" });
  fireEvent.click(opener);
  // Like a button hidden by the narrow layout, the opener has no client rects.
  opener.blur();
  key("Escape", document.body);
  await wait();
  expect(gallery).toHaveFocus();
  key("ArrowLeft", gallery);
  expect(front()).toHaveAccessibleName(drafts.question);
  expect(undoButton()).toBeNull();
});

it("leaves keys and swipes on the image strip to the gallery, including Escape with an answer pending", async () => {
  vi.spyOn(api, "questionImage").mockResolvedValue(new Blob(["GIF89a"]));
  const { ready, answer } = renderQuestions({ phone: true, open: [limit, { ...drafts, images }, later] });
  await ready();
  key("1");
  await pause();
  const thumb = card().getByRole("button", { name: "Draft list" });
  thumb.focus();
  key("ArrowRight", thumb);
  key("ArrowLeft", thumb);
  key("ArrowDown", thumb);
  key("Escape", thumb);
  expect(drag(-180, 0, thumb).native).toBe(true);
  expect(wheel(200, thumb)).toBe(true);
  await pause();
  expect(front()).toHaveAccessibleName(drafts.question);
  expect(undoButton()).toBeVisible();
  expect(answer).not.toHaveBeenCalled();
  fireEvent.click(thumb);
  expect(screen.getByRole("dialog", { name: "Draft list" })).toBeVisible();
});

it("keeps the deck idle when Next disappears with focus and restores the opener on Escape", async () => {
  vi.spyOn(api, "questionImage").mockResolvedValue(new Blob(["GIF89a"]));
  const { ready } = renderQuestions({ open: [limit, { ...drafts, images }, later] });
  await ready();
  key("1");
  await pause();
  const opener = card().getByRole("button", { name: "Open Draft list" });
  vi.spyOn(opener, "getClientRects").mockReturnValue([new DOMRect()] as unknown as DOMRectList);
  fireEvent.click(opener);
  const next = screen.getByRole("button", { name: "Next file" });
  next.focus();
  fireEvent.click(next);
  expect(next).not.toBeInTheDocument();
  expect(document.body).toHaveFocus();
  key("ArrowLeft", document.body);
  expect(screen.getByRole("dialog", { name: "Draft list" })).toBeVisible();
  key("Escape", document.body);
  await wait();
  expect(screen.queryByRole("dialog")).toBeNull();
  expect(opener).toHaveFocus();
  key("ArrowRight", opener);
  key("Escape", opener);
  expect(front()).toHaveAccessibleName(drafts.question);
  expect(undoButton()).toBeVisible();
});

it("shows one whole card, the blocking ones first, and passes them without an answer", async () => {
  const { ready, answer, onOpen } = renderQuestions();
  await ready();
  expect(front()).toHaveAccessibleName(limit.question);
  for (const text of ["Context", limit.context, "Problem", limit.problem, "Options", "≈ 6 h", "≈ 2.5 h", "0 h", "Recommendation", limit.reason, "Blocks the task"]) {
    expect(card().getByText(text, { exact: false, selector: "h3, p, span" })).toBeVisible();
  }
  expect(card().getByText("Refuse at once.")).toBeVisible();
  expect(screen.getByText("1 of 3")).toBeVisible();
  expect(screen.getByRole("button", { name: "Previous question" })).toBeDisabled();
  key("ArrowDown");
  expect(front()).toHaveAccessibleName(drafts.question);
  fireEvent.click(screen.getByRole("button", { name: "Next question" }));
  expect(front()).toHaveAccessibleName(later.question);
  expect(card().getByText("Can wait")).toBeVisible();
  key("ArrowDown");
  expect(front()).toHaveAccessibleName(later.question);
  key("ArrowUp");
  expect(front()).toHaveAccessibleName(drafts.question);
  fireEvent.click(card().getByTitle("Open chat"));
  expect(onOpen).toHaveBeenCalled();
  await wait(10_000);
  expect(answer).not.toHaveBeenCalled();
});

it("has no counter and arrows for one card, and says when none is left", async () => {
  const { ready } = renderQuestions({ open: [limit] });
  await ready();
  expect(screen.queryByText(/1 of/)).toBeNull();
  expect(screen.queryByRole("button", { name: "Next question" })).toBeNull();
  fireEvent.click(card().getByRole("button", { name: /Slow down/ }));
  await pause();
  expect(screen.getByText("All decided")).toBeVisible();
  expect(undoButton()).toBeVisible();
  fireEvent.click(screen.getByRole("button", { name: "See the answered ones" }));
  expect(screen.getByRole("heading", { name: "Answered" })).toBeVisible();
});

it("answers at once with an option, its number key and Undo", async () => {
  const { ready, answer } = renderQuestions();
  await ready();
  fireEvent.click(card().getByRole("button", { name: /Slow down/ }));
  expect(front()).toHaveAccessibleName(drafts.question);
  expect(screen.getByText("Slow down", { selector: ".deck-undo strong" })).toBeVisible();
  fireEvent.click(undoButton()!);
  expect(front()).toHaveAccessibleName(limit.question);
  expect(undoButton()).toBeNull();
  key("4");
  key("ArrowRight");
  expect(undoButton()).toBeNull();
  key("3");
  await wait(5000);
  expect(answer.mock.calls.map(call => call[2])).toEqual([{ choice: 3, text: "" }]);
});

it("takes the last answer back with Escape, but leaves the field first", async () => {
  const { ready, answer } = renderQuestions();
  await ready();
  key("1");
  act(() => field().focus());
  key("Escape", field());
  expect(undoButton()).toBeVisible();
  expect(field()).not.toHaveFocus();
  key("Escape");
  expect(front()).toHaveAccessibleName(limit.question);
  await wait(10_000);
  expect(answer).not.toHaveBeenCalled();
});

it.each([
  { side: "right", dx: 160, arrow: "ArrowRight", choice: 1 },
  { side: "left", dx: -160, arrow: "ArrowLeft", choice: 2 },
])("answers a yes/no question to the $side", async ({ dx, arrow, choice }) => {
  const { ready, answer } = renderQuestions({ open: [drafts, limit] });
  await ready();
  expect(card().getAllByRole("button", { name: /^(Yes|No)/ }).map(button => button.dataset.answer)).toEqual(["no", "yes"]);
  drag(dx, 10);
  expect(front()).toHaveAccessibleName(limit.question);
  fireEvent.click(undoButton()!);
  key(arrow);
  await wait(5000);
  expect(answer.mock.calls.map(call => call[2])).toEqual([{ choice, text: "" }]);
});

it("drops a gesture when another card comes to the front during it", async () => {
  const { ready, serve } = renderQuestions({ open: [drafts, { ...drafts, number: 20, question: "Delete the old export?" }, later] });
  await ready();
  const mouse = (type: "mouseDown" | "mouseMove" | "mouseUp", on: Element | Window, clientX: number, clientY: number) =>
    fireEvent[type](on, { button: 0, clientX, clientY });
  mouse("mouseDown", card().getByText(drafts.context), 200, 300);
  mouse("mouseMove", window, 300, 300);
  await serve(listOf([{ ...drafts, number: 20, question: "Delete the old export?" }, later]));
  mouse("mouseMove", window, 360, 300);
  expect(front().style.transform).toBe("");
  mouse("mouseUp", window, 400, 300);
  expect(undoButton()).toBeNull();
  expect(front()).toHaveAccessibleName("Delete the old export?");
  // The same for passing a card.
  mouse("mouseDown", card().getByText(drafts.context), 200, 300);
  mouse("mouseMove", window, 200, 200);
  key("ArrowDown");
  key("ArrowUp");
  key("ArrowDown");
  mouse("mouseUp", window, 200, 400);
  expect(front()).toHaveAccessibleName(later.question);
  // The deck stops ignoring the click of the drag.
  await wait();
});

it("does not answer a choice with a swipe or a short pull", async () => {
  const { ready } = renderQuestions();
  await ready();
  drag(200, 10);
  expect(front()).toHaveAccessibleName(limit.question);
  key("ArrowDown");
  drag(20, 5);
  expect(front()).toHaveAccessibleName(drafts.question);
  expect(undoButton()).toBeNull();
});

it("scrolls a long card before a gesture passes it", async () => {
  hidden = 300;
  const { ready } = renderQuestions();
  await ready();
  const body = () => front().querySelector<HTMLElement>(".deck-body")!;
  expect(drag(0, -200).native).toBe(true);
  expect(front()).toHaveAccessibleName(limit.question);
  wheel(100);
  body().scrollTop = 300;
  // The inertia of the same movement at the edge.
  wheel(100);
  expect(front()).toHaveAccessibleName(limit.question);
  await pause();
  wheel(100);
  expect(front()).toHaveAccessibleName(drafts.question);
  // One movement passes one card and does not scroll the next.
  expect(wheel(100)).toBe(false);
  expect(front()).toHaveAccessibleName(drafts.question);
  await pause();
  body().scrollTop = 0;
  expect(drag(0, 200).native).toBe(false);
  expect(front()).toHaveAccessibleName(limit.question);
});

it("scrolls the text above Yes and No with a gesture that starts on them", async () => {
  hidden = 300;
  const { ready } = renderQuestions({ open: [drafts, limit] });
  await ready();
  const body = front().querySelector<HTMLElement>(".deck-body")!;
  const button = card().getByRole("button", { name: /^No/ });
  expect(body).not.toContainElement(button);
  drag(0, -200, button);
  expect(body.scrollTop).toBe(200);
  wheel(60, button);
  expect(body.scrollTop).toBe(260);
  body.scrollTop = 300;
  drag(0, -200, button);
  expect(front()).toHaveAccessibleName(limit.question);
  expect(undoButton()).toBeNull();
});

it("passes one card with the fading inertia of a wheel, and another with a new flick over it", async () => {
  const { ready } = renderQuestions();
  await ready();
  const spin = async (...sizes: number[]) => {
    for (const size of sizes) {
      wheel(size);
      await wait(100);
    }
  };
  // Uneven, as browsers join the events of a trackpad.
  await spin(60, 120, 60, 100, 50, 80, 40, 30, 15, 24, 10);
  expect(front()).toHaveAccessibleName(drafts.question);
  await spin(60, 90, 40);
  expect(front()).toHaveAccessibleName(later.question);
});

it("passes one card with one steady movement whose events a busy page gets joined", async () => {
  const { ready } = renderQuestions();
  await ready();
  for (const events of [...Array(20).fill(1), 2, 1, 1, 5, 1, 2, 2, 1, 3, 1, 1]) {
    await wait(25 * events);
    wheel(40 * events);
  }
  expect(front()).toHaveAccessibleName(drafts.question);
});

it("only scrolls an unfolded card until it is folded or answered", async () => {
  const { ready } = renderQuestions({ open: [{ ...limit, details: "| Client | Load |\n| --- | --- |\n| Mobile | 220 |" }, drafts] });
  await ready();
  expect(card().queryByText("Mobile")).toBeNull();
  fireEvent.click(card().getByRole("button", { name: "Expand" }));
  expect(card().getByText("Mobile")).toBeVisible();
  const scrollBy = vi.fn();
  front().querySelector(".deck-body")!.scrollBy = scrollBy;
  key("ArrowDown");
  expect(scrollBy).toHaveBeenCalledWith({ top: 90 });
  wheel(100);
  expect(drag(0, -200).native).toBe(true);
  expect(screen.getByRole("button", { name: "Next question" })).toBeDisabled();
  expect(front()).toHaveAccessibleName(limit.question);
  fireEvent.click(card().getByRole("button", { name: "Collapse" }));
  key("ArrowDown");
  expect(front()).toHaveAccessibleName(drafts.question);
});

it("offers to unfold a card only when a text is cut", async () => {
  const { ready } = renderQuestions();
  await ready();
  expect(card().queryByRole("button", { name: "Expand" })).toBeNull();
  cleanup();
  hidden = 20;
  const cut = renderQuestions();
  await cut.ready();
  expect(card().getByRole("button", { name: "Expand" })).toBeVisible();
});

it("sends the text of the field as an answer, or as a comment on an option", async () => {
  const { ready, answer } = renderQuestions();
  await ready();
  act(() => field().focus());
  fireEvent.change(field(), { target: { value: " Neither " } });
  // Keys and gestures belong to the field while it has the focus.
  key("2", field());
  drag(0, -200);
  expect(front()).toHaveAccessibleName(limit.question);
  fireEvent.keyDown(field(), { key: "Enter" });
  expect(front()).toHaveAccessibleName(drafts.question);
  fireEvent.change(field(), { target: { value: "Not this week" } });
  fireEvent.click(card().getByRole("button", { name: /^No/ }));
  await wait(5000);
  expect(answer.mock.calls.map(call => call.slice(1, 3))).toEqual([[17, { choice: 0, text: "Neither" }], [18, { choice: 2, text: "Not this week" }]]);
});

it("does not send an answer that is too long", async () => {
  const { ready } = renderQuestions();
  await ready();
  fireEvent.change(field(), { target: { value: "ø".repeat(2049) } });
  expect(card().getByText(/Too long by about/)).toBeVisible();
  key("1");
  expect(front()).toHaveAccessibleName(limit.question);
  expect(undoButton()).toBeNull();
});

it("returns a card whose answer was not sent, without moving the user", async () => {
  const { ready, answer } = renderQuestions();
  await ready();
  answer.mockRejectedValueOnce(refusal(503, "conversation_unconfirmed"));
  fireEvent.change(field(), { target: { value: "Carefully" } });
  fireEvent.click(card().getByRole("button", { name: /Slow down/ }));
  await wait(5000);
  expect(front()).toHaveAccessibleName(drafts.question);
  expect(screen.getByText("An answer may not have been sent.")).toBeVisible();
  fireEvent.click(screen.getByRole("button", { name: "Show" }));
  expect(front()).toHaveAccessibleName(limit.question);
  expect(card().getByRole("alert")).toHaveTextContent("Slow down. Pandbox could not confirm the answer.");
  expect(field()).toHaveValue("Carefully");
  fireEvent.click(card().getByRole("button", { name: "Try again" }));
  // The first request may have arrived: Undo would promise too much.
  expect(undoButton()).toBeNull();
  const [first, second] = answer.mock.calls;
  expect(second).toEqual(first);
});

it("shows an answer whose question closed elsewhere until it is dismissed", async () => {
  const { ready, serve, answer } = renderQuestions();
  await ready();
  key("2");
  await serve(listOf([drafts, later], [closedOf(limit, { state: "withdrawn", close_reason: "Moot" })]));
  expect(undoButton()).toBeNull();
  expect(screen.getByText("A question closed before your answer.")).toBeVisible();
  fireEvent.click(screen.getByRole("button", { name: "Show" }));
  expect(card().getByText("Closed by the agent: Moot")).toBeVisible();
  expect(card().getByText("2. Slow down")).toBeVisible();
  fireEvent.click(card().getByRole("button", { name: "Dismiss" }));
  expect(screen.getByText("1 of 2")).toBeVisible();
  await wait(10_000);
  expect(answer).not.toHaveBeenCalled();
});

it("keeps the time to undo while the user looks at a chat", async () => {
  const { ready, answer, app } = renderQuestions();
  await ready();
  key("2");
  act(() => app.showPage(false));
  await wait(2000);
  act(() => app.showPage(true));
  expect(undoButton()).toBeVisible();
  act(() => app.showPage(false));
  await wait(2999);
  expect(answer).not.toHaveBeenCalled();
  await wait(1);
  expect(answer).toHaveBeenCalledTimes(1);
});

it("opens at the wanted question", async () => {
  const { ready } = renderQuestions({ wanted: 19 });
  await ready();
  expect(front()).toHaveAccessibleName(later.question);
  key("ArrowUp");
  expect(front()).toHaveAccessibleName(drafts.question);
});

it("keeps its card when a more urgent question arrives", async () => {
  const { ready, serve } = renderQuestions({ open: [limit, later], wanted: 19 });
  await ready();
  await serve(listOf([limit, drafts, later]));
  expect(front()).toHaveAccessibleName(later.question);
  expect(screen.getByText("3 of 3")).toBeVisible();
});

function dictation(text = "Only for new clients") {
  vi.stubGlobal("isSecureContext", true);
  vi.stubGlobal("MediaRecorder", { isTypeSupported: () => true });
  Object.defineProperty(navigator, "mediaDevices", { configurable: true, value: { getUserMedia: vi.fn() } });
  const voice = harness({ transcribe: async () => ({ text }) });
  return { ...voice, record: async () => {
    fireEvent.click(card().getByRole("button", { name: "Click to record" }));
    voice.grant();
    await voice.flush();
  } };
}

it("dictates into the field and never sends by itself", async () => {
  const voice = dictation();
  const { ready, answer } = renderQuestions({ voice: { controller: voice.controller, openai: true } });
  await ready();
  await voice.record();
  expect(card().queryByRole("button", { name: "Transcribe & Send" })).toBeNull();
  // Nothing answers or passes the card while it listens.
  key("1");
  key("ArrowDown");
  drag(0, -200);
  expect(card().getByRole("button", { name: /Slow down/ })).toBeDisabled();
  expect(screen.getByRole("button", { name: "Next question" })).toBeDisabled();
  expect(front()).toHaveAccessibleName(limit.question);
  fireEvent.click(card().getByRole("button", { name: "Transcribe" }));
  await voice.flush();
  expect(field()).toHaveValue("Only for new clients");
  await wait(10_000);
  expect(answer).not.toHaveBeenCalled();
});

it.each(["the card was left", "its text changed"])("keeps a transcript for a manual insert when %s", async reason => {
  const voice = dictation();
  const { ready, app, serve } = renderQuestions({ voice: { controller: voice.controller, openai: true } });
  await ready();
  await voice.record();
  if (reason === "the card was left") await serve(listOf([drafts, later]));
  else act(() => app.state.drafts.set("c1:17", { choice: 0, text: "Typed" }));
  act(() => voice.controller.stop());
  await voice.flush();
  expect(voice.controller.getSnapshot().results.map(result => result.text)).toEqual(["Only for new clients"]);
  expect(field()).toHaveValue(reason === "the card was left" ? "" : "Typed");
});

it("has no microphone without an OpenAI key", async () => {
  const voice = dictation();
  const { ready } = renderQuestions({ voice: { controller: voice.controller, openai: false } });
  await ready();
  expect(card().queryByRole("button", { name: /record|voice|microphone/i })).toBeNull();
});

it("leaves the answer keys to a button outside that has the focus", async () => {
  const { ready, app } = renderQuestions();
  const outside = document.body.appendChild(document.createElement("button"));
  try {
    outside.focus();
    await ready();
    // The page that opens takes the focus of the button that opened it.
    expect(front()).toContainElement(document.activeElement as HTMLElement);
    outside.focus();
    key("1", outside);
    expect(app.state.held).toBeUndefined();
    key("ArrowDown", outside);
    expect(front()).toHaveAccessibleName(drafts.question);
    key("ArrowRight", outside);
    expect(app.state.held).toBeUndefined();
    key("ArrowRight");
    expect(app.state.held?.question).toBe(drafts);
  } finally {
    outside.remove();
  }
});
