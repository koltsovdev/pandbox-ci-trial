// @vitest-environment jsdom
import "@testing-library/jest-dom/vitest";
import { act, cleanup, createEvent, fireEvent, screen } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, onTestFinished, vi } from "vitest";
import { api } from "../../api";
import { harness } from "../voice/voice.test.fixtures";
import { selectThumbnailAction, thumbnailActionProperty } from "./QuestionGallery";
import { card, closedOf, drafts, front, later, limit, listOf, pendingOf, refusal, renderQuestions, session, wait } from "./questions.test.fixtures";

const field = () => card().getByLabelText("Your own answer");
const key = (key: string, target: Element | Window = window) => fireEvent.keyDown(target, { key });
const undoButton = () => screen.queryByRole("button", { name: /^Undo/ });

/** jsdom has no layout: the text of a card is `hidden` pixels taller than its place, and Yes and No fit. */
let hidden = 0;
beforeEach(() => {
  hidden = 0;
  Object.defineProperty(Range.prototype, "getClientRects", { configurable: true, value: () => [
    { left: 10, right: 140, top: 20, bottom: 38 },
  ] });
  vi.spyOn(Element.prototype, "clientHeight", "get").mockReturnValue(100);
  vi.spyOn(Element.prototype, "scrollHeight", "get").mockImplementation(function (this: Element) {
    return this.matches("[data-sides]") ? 100 : 100 + hidden;
  });
});
afterEach(() => {
  Reflect.deleteProperty(Range.prototype, "getClientRects");
  Reflect.deleteProperty(navigator, "clipboard");
  window.getSelection()?.removeAllRanges();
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

// jsdom does not apply the wide card's container query.
function wideGallery() {
  const style = document.createElement("style");
  style.textContent = `.question-gallery { ${thumbnailActionProperty}: ${selectThumbnailAction}; }`;
  document.head.append(style);
  onTestFinished(() => style.remove());
}

const images = ["Draft list", "Published list"].map((caption, index) => ({
  caption, type: "image/gif" as const, width: 480, height: index ? 1200 : 320, size: 12,
}));

it("loads only the front question, selects a thumbnail and opens its caption in the viewer", async () => {
  wideGallery();
  const read = vi.spyOn(api, "questionImage").mockResolvedValue(new Blob(["GIF89a"]));
  let finish!: (blob: Blob) => void;
  read.mockReturnValueOnce(new Promise(resolve => { finish = resolve; }));
  const { ready } = renderQuestions({ open: [limit, { ...drafts, images }, { ...later, images }] });
  await ready();
  expect(read).not.toHaveBeenCalled();
  key("ArrowDown");
  await pause();
  expect(front().style.getPropertyValue("--deck-width")).toBe("70rem");
  expect(read.mock.calls.map(call => call[4])).toEqual(["card"]);
  finish(new Blob(["GIF89a"]));
  await pause();
  await pause();
  expect(read.mock.calls.map(([id, number, index]) => [id, number, index])).toEqual([["c1", 18, 0], ["c1", 18, 1]]);
  const tall = card().getByRole("button", { name: "Published list" });
  expect(tall.querySelector("img")).toHaveAttribute("data-tall");
  fireEvent.click(tall);
  await pause();
  expect(card().getByRole("button", { name: "Open Published list" }).querySelector("img")).not.toHaveAttribute("data-tall");
  expect(card().getByText("2 / 2")).toBeVisible();
  fireEvent.click(card().getByRole("button", { name: "Open Published list" }));
  expect(screen.getByRole("dialog", { name: "Published list" })).toBeVisible();
  await pause();
  expect(screen.getByRole("img", { name: "Published list" })).toBeVisible();
  expect(read.mock.calls.map(([, , i, , preview]) => [i, preview])).toEqual([
    [0, "card"], [1, "thumb"], [1, "card"], [1, undefined],
  ]);
});

function recordDownloads() {
  const save = vi.fn((_blob: Blob) => "blob:saved");
  vi.stubGlobal("URL", Object.assign(Object.create(URL), { createObjectURL: save, revokeObjectURL: vi.fn() }));
  vi.spyOn(HTMLAnchorElement.prototype, "click").mockImplementation(() => {});
  return save;
}

it("shows a cached card while the original loads and shares the original with Download", async () => {
  wideGallery();
  const save = recordDownloads();
  const original = new Blob(["GIF89a123456"]);
  let finish!: (blob: Blob) => void;
  const read = vi.spyOn(api, "questionImage").mockResolvedValueOnce(new Blob(["GIF89a"]))
    .mockReturnValue(new Promise(resolve => { finish = resolve; }));
  const { ready } = renderQuestions({ open: [{ ...drafts, images: images.slice(0, 1) }] });
  await ready();
  await pause();
  const opener = card().getByRole("button", { name: "Open Draft list" });
  const copy = opener.querySelector("img")!.src;
  fireEvent.click(opener);
  const picture = () => screen.getByRole("img", { name: "Draft list" });
  expect(picture()).toHaveAttribute("src", copy);
  expect(screen.getByRole("dialog")).toHaveTextContent("Loading…");
  expect(screen.queryByRole("button", { name: "Zoom in" })).toBeNull();
  fireEvent.click(screen.getByRole("button", { name: "Download Draft list" }));
  expect(save).not.toHaveBeenCalled();
  finish(original);
  await pause();
  expect(picture()).not.toHaveAttribute("src", copy);
  expect(screen.getByRole("dialog")).not.toHaveTextContent("Loading…");
  expect(save).toHaveBeenCalledOnce();
  expect(save.mock.calls[0][0]).toBe(original);
  expect(read.mock.calls.map(call => call[4])).toEqual(["card", undefined]);
});

it("reuses an original returned for a thumbnail for the card, viewer and download", async () => {
  wideGallery();
  const save = recordDownloads();
  const original = new Blob(["GIF89a123456"]);
  const read = vi.spyOn(api, "questionImage").mockResolvedValue(original);
  const { ready } = renderQuestions({ open: [{ ...drafts, images }] });
  await ready();
  await pause();
  await pause();
  fireEvent.click(card().getByRole("button", { name: "Published list" }));
  fireEvent.click(card().getByRole("button", { name: "Open Published list" }));
  expect(screen.getByRole("img", { name: "Published list" })).toBeVisible();
  fireEvent.click(screen.getByRole("button", { name: "Download Published list" }));
  expect(save).toHaveBeenCalledOnce();
  expect(save.mock.calls[0][0]).toBe(original);
  expect(read.mock.calls.map(([, , i, , preview]) => [i, preview])).toEqual([[0, "card"], [1, "thumb"]]);
});

it("skips a cropped thumbnail and reports a shared load failure with Retry", async () => {
  let fail!: (reason: unknown) => void;
  const read = vi.spyOn(api, "questionImage").mockResolvedValueOnce(new Blob(["GIF89a"]))
    .mockReturnValue(new Promise((_, reject) => { fail = reject; }));
  const { ready } = renderQuestions({ phone: true, open: [{ ...drafts, images: images.slice(1) }] });
  await ready();
  await pause();
  fireEvent.click(card().getByRole("button", { name: "Published list" }));
  expect(screen.queryByRole("img", { name: "Published list" })).toBeNull();
  expect(screen.getByRole("dialog")).toHaveTextContent("Loading Published list…");
  fireEvent.click(screen.getByRole("button", { name: "Download Published list" }));
  fail(refusal(503, "unavailable"));
  await pause();
  expect(screen.getByRole("dialog")).toHaveTextContent("Download failed. Try again.");
  expect(screen.getByRole("button", { name: "Retry" })).toBeEnabled();
  expect(read.mock.calls.map(call => call[4])).toEqual(["thumb", undefined]);
});

it("keeps an image available for download when the browser cannot decode it", async () => {
  wideGallery();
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
  expect(read).toHaveBeenCalledTimes(2);
});

it("retries a failed picture and keeps focus in the gallery when the opener disappears", async () => {
  wideGallery();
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
  expect(answer).toHaveBeenCalledOnce();
  fireEvent.click(thumb);
  expect(screen.getByRole("dialog", { name: "Draft list" })).toBeVisible();
});

it("keeps the deck idle when Next disappears with focus and restores the opener on Escape", async () => {
  wideGallery();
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
  const departing = front();
  fireEvent.click(card().getByRole("button", { name: /Slow down/ }));
  await wait();
  expect(departing).toBeInTheDocument();
  expect(departing).toHaveAttribute("data-leaving", "up");
  expect(front()).toHaveAccessibleName(drafts.question);
  expect(screen.getByText("Slow down", { selector: ".deck-undo strong" })).toBeVisible();
  fireEvent.click(undoButton()!);
  await wait();
  expect(front()).toHaveAccessibleName(limit.question);
  expect(undoButton()).toBeNull();
  key("4");
  key("ArrowRight");
  expect(undoButton()).toBeNull();
  key("3");
  await wait(5000);
  expect(answer.mock.calls.map(call => call[2])).toEqual([{ choice: 2, text: "" }, { choice: 3, text: "" }]);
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
  await wait();
  expect(front()).toHaveAccessibleName(limit.question);
  await wait(10_000);
  expect(answer).toHaveBeenCalledOnce();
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
  await wait();
  key(arrow);
  await wait(5000);
  expect(answer.mock.calls.map(call => call[2])).toEqual([{ choice, text: "" }, { choice, text: "" }]);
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
  act(() => field().focus());
  expect(key("ArrowDown", field())).toBe(true);
  expect(field()).toHaveFocus();
  act(() => field().blur());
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

it("pages from a single line, keeps the draft and gives the next card its number keys", async () => {
  const { ready, answer } = renderQuestions({ open: [limit, later] });
  await ready();
  const first = field() as HTMLTextAreaElement;
  act(() => first.focus());
  fireEvent.change(first, { target: { value: "My note" } });
  first.setSelectionRange(3, 3);
  expect(key("ArrowDown", first)).toBe(false);
  expect(front()).toHaveAccessibleName(later.question);
  expect(front().querySelector(".deck-body")).toHaveFocus();
  act(() => field().focus());
  expect(key("ArrowUp", field())).toBe(false);
  expect(field()).toHaveValue("My note");
  key("1", document.activeElement!);
  expect(answer).toHaveBeenCalledWith("c1", limit.number, { choice: 1, text: "My note" }, expect.any(String));
  await wait();
});

it.each(["ArrowUp", "ArrowDown"])("leaves %s inside multiple lines until the very edge", async arrow => {
  const { ready } = renderQuestions();
  await ready();
  key("ArrowDown");
  const input = field() as HTMLTextAreaElement;
  act(() => input.focus());
  const value = "First\nLast";
  fireEvent.change(input, { target: { value } });
  const edge = arrow === "ArrowUp" ? 0 : value.length;
  for (const index of [1, value.length - 1, value.length - edge]) {
    input.setSelectionRange(index, index);
    expect(key(arrow, input)).toBe(true);
    expect(input).toHaveFocus();
  }
  input.setSelectionRange(edge, edge);
  expect(key(arrow, input)).toBe(false);
  expect(front()).toHaveAccessibleName(arrow === "ArrowUp" ? limit.question : later.question);
});

it("keeps native field arrows at the end of the deck, with modifiers, IME or a selection", async () => {
  const { ready } = renderQuestions();
  await ready();
  const input = field() as HTMLTextAreaElement;
  act(() => input.focus());
  expect(key("ArrowUp", input)).toBe(true);
  for (const extra of [{ shiftKey: true }, { altKey: true }, { ctrlKey: true }, { metaKey: true }, { isComposing: true }, { repeat: true }])
    expect(fireEvent.keyDown(input, { key: "ArrowDown", ...extra })).toBe(true);
  fireEvent.change(input, { target: { value: "Note" } });
  input.select();
  expect(key("ArrowDown", input)).toBe(true);
  expect(input).toHaveFocus();
  expect(front()).toHaveAccessibleName(limit.question);
});

it("pages only once while the arrow that left the field is held", async () => {
  const { ready } = renderQuestions();
  await ready();
  act(() => field().focus());
  key("ArrowDown", field());
  fireEvent.keyDown(document.activeElement!, { key: "ArrowDown", repeat: true });
  expect(front()).toHaveAccessibleName(drafts.question);
  key("ArrowDown");
  expect(front()).toHaveAccessibleName(later.question);
  act(() => field().focus());
  expect(key("ArrowDown", field())).toBe(true);
  expect(field()).toHaveFocus();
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
  fireEvent.click(card().getByRole("button", { name: /^No/ }), { detail: 1 });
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
  fireEvent.change(field(), { target: { value: "My draft" } });
  key("ArrowDown");
  expect(front()).toHaveAccessibleName(drafts.question);
  await serve(listOf([drafts, later], [closedOf(limit, { state: "withdrawn", close_reason: "Moot" })]));
  expect(undoButton()).toBeNull();
  expect(screen.getByText("A question closed before your answer.")).toBeVisible();
  fireEvent.click(screen.getByRole("button", { name: "Show" }));
  expect(card().getByText("Closed by the agent: Moot")).toBeVisible();
  expect(card().getByText("My draft")).toBeVisible();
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
  expect(answer).toHaveBeenCalledOnce();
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
  expect(card().getByRole("button", { name: /Slow down/ })).toHaveAttribute("aria-disabled", "true");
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

it("takes back one local answer per Escape and ignores repeat and clicks during Undo", async () => {
  const { ready, undo, questions, answer } = renderQuestions();
  await ready();
  key("1");
  key("ArrowRight");
  await wait();
  const [first, second] = answer.mock.calls.map(call => call[3]);
  const pending = pendingOf(limit, first);
  questions.mockResolvedValue({ ...listOf([drafts, later]), pending: [pending] });
  let release!: () => void;
  undo.mockImplementationOnce((conversation_id, number) => new Promise(resolve => {
    release = () => resolve({ server_time: "2026-12-25T11:00:01.000Z",
      action: { kind: "answer", conversation_id, number, state: "cancelled", action_id: second, can_undo: false } });
  }));
  key("Escape");
  key("Escape");
  expect(undoButton()).toBeDisabled();
  fireEvent.click(undoButton()!);
  expect(undo.mock.calls).toEqual([["c1", drafts.number, second]]);
  expect(front()).toHaveAccessibleName(later.question);
  await act(async () => release());
  expect(front()).toHaveAccessibleName(drafts.question);
  fireEvent.keyDown(window, { key: "Escape", repeat: true });
  expect(undo).toHaveBeenCalledOnce();
  questions.mockResolvedValue(listOf([limit, drafts, later]));
  key("Escape");
  await wait();
  expect(undo.mock.calls[1]).toEqual(["c1", limit.number, first]);
  expect(front()).toHaveAccessibleName(limit.question);
});

it("explains an expired Undo without returning the answered card", async () => {
  const { ready, undo, questions, answer } = renderQuestions();
  await ready();
  key("2");
  await wait();
  const error = refusal(409, "undo_expired");
  Object.assign(error.body, { server_time: "2026-12-25T11:00:05.000Z", action: {
    conversation_id: "c1", number: limit.number, kind: "answer", action_id: answer.mock.calls[0][3], state: "executed", can_undo: false,
  } });
  undo.mockRejectedValueOnce(error);
  questions.mockResolvedValue(listOf([drafts, later], [closedOf(limit, { state: "answered", choice: 2 })]));
  key("Escape");
  await wait();
  expect(undoButton()).toBeNull();
  expect(front()).toHaveAccessibleName(drafts.question);
  expect(screen.getByRole("alert")).toHaveTextContent("Your answer was already sent");
});

it.each(["focus", "draft"])("keeps the current field with %s editable while another device answers", async mode => {
  const { ready, serve, answer } = renderQuestions();
  await ready();
  const input = field();
  if (mode === "focus") act(() => input.focus());
  else fireEvent.change(input, { target: { value: "Local" } });
  const pending = pendingOf(limit);
  pending.action.can_undo = false;
  await serve({ ...listOf([drafts, later]), pending: [pending] });
  expect(field()).toBe(input);
  expect(screen.getByText("Answer pending on another device")).toBeVisible();
  if (mode === "focus") expect(input).toHaveFocus();
  fireEvent.change(input, { target: { value: "Still typing" } });
  expect(card().getByRole("button", { name: /Slow down/ })).toHaveAttribute("aria-disabled", "true");
  expect(card().getByRole("button", { name: "Send" })).toBeDisabled();
  fireEvent.keyDown(input, { key: "Enter" });
  act(() => input.blur());
  key("2");
  expect(answer).not.toHaveBeenCalled();
  await serve(listOf([{ ...limit, last_action: { ...pendingOf(limit).action, state: "cancelled", can_undo: false } }, drafts, later]));
  expect(field()).toBe(input);
  expect(input).toHaveValue("Still typing");
  expect(card().getByRole("button", { name: /Slow down/ })).not.toHaveAttribute("aria-disabled");
  expect(card().getByRole("button", { name: "Send" })).toBeEnabled();
});

it("shows the draft as missed only when the remote answer executes", async () => {
  const { ready, serve } = renderQuestions();
  await ready();
  fireEvent.change(field(), { target: { value: "Local" } });
  await serve({ ...listOf([drafts]), pending: [pendingOf(limit)] });
  expect(front()).toHaveAccessibleName(limit.question);
  await serve(listOf([drafts], [closedOf(limit, { state: "answered", choice: 1, choice_label: "Refuse at once" })]));
  expect(screen.getByText("Answered on another device")).toBeVisible();
  expect(card().getByText("Local")).toBeVisible();
  expect(card().getByText("Your answer was not sent:")).toBeVisible();
});

it("shows the latest notice for three seconds before a deletion that failed", async () => {
  const { ready, serve, app, onOpen } = renderQuestions();
  await ready();
  const undeleted = { ...session, id: "s2", display_identity: { name: "dubai" } } as typeof session;
  act(() => app.showDeletion({ undeleted }));
  expect(screen.getByRole("alert")).toHaveTextContent("Sandbox dubai wasn’t deleted");
  fireEvent.change(field(), { target: { value: "Local" } });
  await serve(listOf([drafts], [closedOf(limit, { state: "answered", choice: 1, choice_label: "Refuse at once" })]));
  expect(screen.getByText("Answered on another device")).toBeVisible();
  expect(screen.queryByText(/wasn’t deleted/)).toBeNull();
  await wait(3000);
  expect(screen.queryByText("Answered on another device")).toBeNull();
  act(() => app.showDeletion({ undeleted, deleted: {} }));
  expect(screen.getByText("Sandbox was deleted")).toBeVisible();
  act(() => app.showDeletion({ undeleted }));
  await wait(3000);
  fireEvent.click(screen.getByRole("button", { name: "Show" }));
  expect(onOpen).toHaveBeenCalledWith(undeleted);
  act(() => app.showDeletion(undefined));
  expect(screen.getByText("Answered on another device")).toBeVisible();
});

it.each(["key", "swipe", "click"])("guards a remote card change against an accidental %s without blocking navigation", async input => {
  const { ready, serve, answer } = renderQuestions();
  await ready();
  await serve({ ...listOf([drafts, later]), pending: [pendingOf(limit)] });
  expect(front()).toHaveAccessibleName(drafts.question);
  if (input === "key") key("ArrowRight");
  if (input === "swipe") drag(160, 0);
  if (input === "click") fireEvent.click(card().getByRole("button", { name: /^Yes/ }));
  expect(answer).not.toHaveBeenCalled();
  key("ArrowDown");
  expect(front()).toHaveAccessibleName(later.question);
  await wait(600);
  key("1");
  expect(answer).toHaveBeenCalledOnce();
  await wait();
});

it("leaves a different pending answer to the other device without retrying the POST", async () => {
  const { ready, answer, serve, undo } = renderQuestions({ phone: true });
  await ready();
  const pending = pendingOf(limit);
  Object.assign(pending.action, { choice: 1, text: "Same" });
  answer.mockRejectedValueOnce(refusal(503, "conversation_unconfirmed"));
  fireEvent.change(field(), { target: { value: "Same" } });
  key("2");
  await wait(700);
  await serve({ ...listOf([drafts, later]), pending: [pending] });
  expect(answer).toHaveBeenCalledOnce();
  expect(undoButton()).toBeVisible();
  key("ArrowUp");
  expect(screen.getByText(/On another device:/)).toHaveTextContent("Refuse at once");
  expect(field()).toHaveValue("Same");
  expect(card().getByRole("button", { name: "Send" })).toBeDisabled();
  key("Escape");
  expect(undo).not.toHaveBeenCalled();
});

it("settles a matching answer on another device once it is closed", async () => {
  const { ready, serve } = renderQuestions();
  await ready();
  fireEvent.change(field(), { target: { value: "Same" } });
  const pending = pendingOf(limit);
  pending.action.text = "Same";
  await serve({ ...listOf([drafts, later]), pending: [pending] });
  expect(screen.getByText(/On another device:/)).toHaveTextContent("Same");
  await serve(listOf([drafts, later], [closedOf(limit, { state: "answered", answer: "Same" })]));
  expect(screen.queryByText("Answered on another device")).toBeNull();
  expect(screen.queryByText("Your answer was not sent:")).toBeNull();
  expect(front()).toHaveAccessibleName(drafts.question);
});

it("keeps a late link target behind the card being edited", async () => {
  const { ready, serve } = renderQuestions({ open: [later], wanted: limit.number });
  await ready();
  const input = field();
  act(() => input.focus());
  key("A", input);
  fireEvent.change(input, { target: { value: "A" } });
  await serve(listOf([limit, later]));
  expect(front()).toHaveAccessibleName(later.question);
  expect(input).toHaveFocus();
});

it.each([drafts, later])("guards the shortcuts of $question after an unexpected blur", async next => {
  const { ready, answer, serve } = renderQuestions({ open: [limit, next] });
  await ready();
  const input = field();
  act(() => input.focus());
  key("A", input);
  fireEvent.change(input, { target: { value: "A" } });
  await serve(listOf([next], [closedOf(limit, { state: "answered", answer: "A" })]));
  await wait(700);
  expect(front()).toHaveAccessibleName(next.question);
  const shortcut = next === drafts ? "ArrowRight" : "1";
  key(shortcut);
  expect(answer).not.toHaveBeenCalled();
  key("Escape");
  key(shortcut);
  expect(answer).toHaveBeenCalledOnce();
  await wait();
});

it("does not refocus a linked question when it returns while another answer is being typed", async () => {
  const { ready, serve } = renderQuestions({ wanted: limit.number });
  await ready();
  expect(front()).toHaveAccessibleName(limit.question);
  await serve({ ...listOf([drafts]), pending: [pendingOf(limit)] });
  const input = field();
  act(() => input.focus());
  fireEvent.change(input, { target: { value: "New draft" } });
  await serve(listOf([limit, drafts]));
  expect(front()).toHaveAccessibleName(drafts.question);
  expect(input).toHaveFocus();
  expect(input).toHaveValue("New draft");
});

it("shows the latest deadline, ignores Escape for a remote answer, then reveals the local Undo", async () => {
  const { ready, serve, answer, undo, questions } = renderQuestions();
  const byAction = vi.spyOn(api, "undoQuestionAction");
  await ready();
  key("2");
  await wait();
  const local = pendingOf(limit, answer.mock.calls[0][3]);
  const remote = pendingOf(drafts, "phone");
  Object.assign(remote.action, { choice: 1, text: "Remote comment", undo_until: "2026-12-25T11:00:06.000Z" });
  await serve({ ...listOf([later]), pending: [local, remote], server_time: "2026-12-25T11:00:01.000Z" });
  expect(screen.getByText(/On another device:/)).toHaveTextContent("On another device: Yes");
  expect(screen.getByText("1 more")).toBeVisible();
  expect(undoButton()).not.toHaveAttribute("aria-keyshortcuts");
  expect(undoButton()).not.toHaveTextContent("Esc");
  expect(screen.getByRole("status")).toHaveTextContent(/another device/);
  key("Escape");
  expect(undo).not.toHaveBeenCalled();
  expect(byAction).not.toHaveBeenCalled();
  let confirm!: () => void;
  byAction.mockReturnValueOnce(new Promise(resolve => {
    confirm = () => resolve({ action: { ...remote.action, state: "cancelled", can_undo: false }, server_time: "2026-12-25T11:00:02.000Z" });
  }));
  fireEvent.click(undoButton()!);
  expect(undoButton()).toBeDisabled();
  expect(front()).toHaveAccessibleName(later.question);
  expect(byAction.mock.calls).toEqual([["c1", "phone"]]);
  expect(undo).not.toHaveBeenCalled();
  questions.mockResolvedValue({ ...listOf([drafts, later]), pending: [local] });
  await act(async () => confirm());
  expect(front()).toHaveAccessibleName(drafts.question);
  expect(field()).toHaveValue("Remote comment");
  expect(screen.getByText(/Answer:/)).toHaveTextContent("Answer: Slow down");
  expect(undoButton()).toHaveAttribute("aria-keyshortcuts", "Escape");
  expect(screen.queryByText("1 more")).toBeNull();
});

it("does not move focus for a remote Undo, retries by action ID and preserves the local text", async () => {
  const { ready, serve, questions, undo } = renderQuestions();
  const remote = pendingOf(limit);
  Object.assign(remote.action, { choice: 1, text: "Remote comment" });
  const byAction = vi.spyOn(api, "undoQuestionAction").mockRejectedValueOnce(refusal(503, "conversation_unconfirmed"))
    .mockResolvedValueOnce({ action: { ...remote.action, state: "cancelled", can_undo: false }, server_time: "2026-12-25T11:00:01.000Z" });
  await ready();
  const input = field();
  act(() => input.focus());
  fireEvent.change(input, { target: { value: "My draft" } });
  await serve({ ...listOf([drafts, later]), pending: [remote] });
  expect(field()).toBe(input);
  expect(input).toHaveFocus();
  expect(screen.queryByText("Answer pending on another device")).toBeNull();
  fireEvent.click(undoButton()!);
  await wait();
  expect(screen.getByRole("alert")).toHaveTextContent(/Try again/);
  questions.mockResolvedValue(listOf([limit, drafts, later]));
  fireEvent.click(undoButton()!);
  await wait();
  expect(byAction.mock.calls).toEqual([["c1", "other"], ["c1", "other"]]);
  expect(undo).not.toHaveBeenCalled();
  expect(field()).toHaveValue("My draft");
  expect(undoButton()).toBeNull();
});

it("drops an expired remote answer without offering Escape for another device", async () => {
  const { ready, serve, questions } = renderQuestions();
  await ready();
  const remote = pendingOf(drafts);
  remote.action.choice = 2;
  const error = refusal(409, "undo_expired");
  Object.assign(error.body, { server_time: remote.action.undo_until, action: { ...remote.action, state: "executed", can_undo: false } });
  vi.spyOn(api, "undoQuestionAction").mockRejectedValueOnce(error);
  await serve({ ...listOf([limit]), pending: [remote] });
  questions.mockResolvedValue(listOf([limit], [closedOf(drafts, { state: "answered", choice: 2 })]));
  fireEvent.click(undoButton()!);
  await wait();
  expect(undoButton()).toBeNull();
  expect(front()).toHaveAccessibleName(limit.question);
  expect(screen.getByRole("alert")).toHaveTextContent(/already sent/);
});

function selectText(text: Element) {
  const selection = window.getSelection()!;
  const range = document.createRange();
  range.selectNodeContents(text);
  selection.removeAllRanges();
  selection.addRange(range);
  fireEvent(document, new Event("selectionchange"));
  return selection;
}

it("uses the text cursor on lines and swipes only from their empty tails", async () => {
  const { ready, answer } = renderQuestions({ open: [drafts, limit] });
  await ready();
  const line = card().getByText(drafts.context);
  const pull = (x: number, dx: number, dy: number) => {
    fireEvent.mouseDown(line, { clientX: x, clientY: 40 });
    fireEvent.mouseMove(window, { clientX: x + dx, clientY: 40 + dy });
    fireEvent.mouseUp(window, { clientX: x + dx, clientY: 40 + dy });
  };
  fireEvent.mouseMove(line, { clientX: 50, clientY: 40 });
  expect(line).toHaveAttribute("data-text-cursor");
  pull(50, 170, 0);
  pull(50, 0, -180);
  expect(answer).not.toHaveBeenCalled();
  expect(front()).toHaveAccessibleName(drafts.question);
  fireEvent.mouseMove(line, { clientX: 200, clientY: 40 });
  expect(line).not.toHaveAttribute("data-text-cursor");
  act(() => field().focus());
  const selection = selectText(line);
  pull(200, 0, 0);
  expect(field()).not.toHaveFocus();
  expect(selection.isCollapsed).toBe(true);
  pull(200, 170, 0);
  expect(answer).toHaveBeenCalledOnce();
  await wait();
});

it("treats indentation and the empty end of a short code line as text", async () => {
  const { ready, answer } = renderQuestions({ open: [{ ...drafts, details: "~~~\n  const x = 1;\n~~~" }] });
  await ready();
  fireEvent.click(card().getByRole("button", { name: "Expand" }));
  const pre = front().querySelector("pre")!;
  for (const [target, clientX] of [[pre.querySelector("code")!, 4], [pre, 200]] as const) {
    const point = { clientX, clientY: 30 };
    fireEvent.mouseMove(target, point);
    expect(target).toHaveAttribute("data-text-cursor");
    expect(fireEvent.mouseDown(target, point)).toBe(true);
    fireEvent.mouseMove(window, { ...point, clientX: clientX + 180 });
    expect(front()).not.toHaveAttribute("data-dragging");
    fireEvent.mouseUp(window, { ...point, clientX: clientX + 180 });
    fireEvent.click(target);
  }
  drag(180, 0, pre);
  expect(answer).not.toHaveBeenCalled();
});

it("ignores an option drag that started with the field focused but accepts a fresh click", async () => {
  const { ready, answer } = renderQuestions({ open: [drafts] });
  await ready();
  const option = card().getByRole("button", { name: /^Yes/ });
  const point = { clientX: 200, clientY: 30 };
  act(() => field().focus());
  fireEvent.mouseDown(option, point);
  fireEvent.mouseMove(option, { ...point, clientX: 206 });
  fireEvent.mouseUp(option, point);
  fireEvent.click(option);
  expect(answer).not.toHaveBeenCalled();
  act(() => field().focus());
  fireEvent.mouseDown(option, point);
  fireEvent.mouseUp(option, point);
  fireEvent.click(option);
  expect(answer).toHaveBeenCalledOnce();
  await wait();
});

it.each(["Enter", " "])("keeps the option text selectable and activates with %s", async activation => {
  const { ready, answer } = renderQuestions();
  await ready();
  const option = card().getByRole("button", { name: /Slow down/ });
  const text = card().getByText("Slow down");
  fireEvent.mouseDown(text, { clientX: 20, clientY: 30 });
  const selection = selectText(text);
  fireEvent.mouseUp(text, { clientX: 100, clientY: 30 });
  fireEvent.click(text);
  expect(selection.toString()).toBe("Slow down");
  expect(answer).not.toHaveBeenCalled();
  selection.removeAllRanges();
  fireEvent.keyDown(option, { key: activation });
  fireEvent.keyUp(option, { key: activation });
  expect(answer.mock.calls[0][2].choice).toBe(2);
  await wait();
});

it("keeps the anchor for Shift-click on option text without answering", async () => {
  const { ready, answer } = renderQuestions();
  await ready();
  const text = card().getByText("Slow down");
  const selection = selectText(text);
  selection.getRangeAt(0).setEnd(text.firstChild!, 4);
  const point = { clientX: 100, clientY: 30, shiftKey: true };
  expect(fireEvent.mouseDown(text, point)).toBe(true);
  expect(selection.toString()).toBe("Slow");
  selection.extend(text.firstChild!, 9);
  fireEvent.mouseUp(text, point);
  fireEvent.click(text, point);
  expect(selection.toString()).toBe("Slow down");
  expect(answer).not.toHaveBeenCalled();
});

it("ignores even a one-character drag, then accepts a click on that same text", async () => {
  const { ready, answer } = renderQuestions();
  await ready();
  const text = card().getByText("Slow down");
  const point = { clientX: 20, clientY: 30 };
  fireEvent.mouseDown(text, point);
  const selection = selectText(text);
  selection.getRangeAt(0).setEnd(text.firstChild!, 1);
  fireEvent.mouseUp(text, { ...point, clientX: 24 });
  fireEvent.click(text);
  expect(selection.toString()).toBe("S");
  expect(answer).not.toHaveBeenCalled();
  fireEvent.mouseDown(text, point);
  fireEvent.mouseUp(text, point);
  fireEvent.click(text);
  expect(selection.isCollapsed).toBe(true);
  expect(answer).toHaveBeenCalledOnce();
  await wait();
});

it("does not let a double click answer the next question, but still accepts a swipe", async () => {
  const { ready, answer } = renderQuestions();
  await ready();
  fireEvent.click(card().getByText("Slow down"), { detail: 1 });
  fireEvent.click(card().getByText("Yes"), { detail: 2 });
  expect(answer).toHaveBeenCalledOnce();
  drag(170, 0);
  expect(answer).toHaveBeenCalledTimes(2);
  await wait();
});

it.each(["swipe", "key"])("accepts a click immediately after a %s", async input => {
  const { ready, answer } = renderQuestions({ open: [drafts, limit] });
  await ready();
  if (input === "swipe") drag(170, 0);
  else key("ArrowRight");
  fireEvent.click(card().getByText("Slow down"), { detail: 1 });
  expect(answer).toHaveBeenCalledTimes(2);
  await wait();
});

it("accepts a keyboard submission immediately after a click", async () => {
  const { ready, answer } = renderQuestions();
  await ready();
  fireEvent.click(card().getByText("Slow down"), { detail: 1 });
  fireEvent.change(field(), { target: { value: "Later" } });
  fireEvent.keyDown(field(), { key: "Enter" });
  expect(answer).toHaveBeenCalledTimes(2);
  await wait();
});

it("cancels a touch swipe when a long press selects text and ignores the click from a handle", async () => {
  const { ready, answer } = renderQuestions({ open: [drafts, limit] });
  await ready();
  const text = card().getByText("Yes");
  const touch = (x: number) => ({ clientX: x, clientY: 20 });
  fireEvent.touchStart(text, { touches: [touch(10)] });
  fireEvent.touchMove(text, { touches: [touch(30)] });
  expect(front()).toHaveAttribute("data-dragging");
  const selection = selectText(text);
  expect(front()).not.toHaveAttribute("data-dragging");
  fireEvent.touchEnd(text, { changedTouches: [touch(200)] });
  fireEvent.touchStart(text, { touches: [touch(10)] });
  expect(selection.isCollapsed).toBe(true);
  fireEvent.touchMove(text, { touches: [touch(200)] });
  fireEvent.touchEnd(text, { changedTouches: [touch(200)] });
  fireEvent.click(text, { detail: 1 });
  expect(answer).not.toHaveBeenCalled();
  fireEvent.touchStart(text, { touches: [touch(10)] });
  fireEvent.touchEnd(text, { changedTouches: [touch(10)] });
  fireEvent.click(text);
  expect(answer).toHaveBeenCalledOnce();
  await wait();
});

it("accepts keyboard or screen reader activation after a long press selects text", async () => {
  const { ready, answer } = renderQuestions({ open: [drafts] });
  await ready();
  const text = card().getByText("Yes");
  const point = { clientX: 20, clientY: 30 };
  fireEvent.touchStart(text, { touches: [point] });
  selectText(text);
  fireEvent.touchEnd(text, { changedTouches: [point] });
  fireEvent.click(text, { detail: 0 });
  expect(answer).toHaveBeenCalledOnce();
  await wait();
});

it("leaves Shift+arrows to the browser and consumes the first plain arrow or Escape with a selection", async () => {
  const { ready, answer, undo } = renderQuestions();
  await ready();
  key("1");
  await wait();
  const line = card().getByText(drafts.context);
  const selection = selectText(line);
  for (const key of ["ArrowDown", "ArrowLeft"]) expect(fireEvent.keyDown(window, { key, shiftKey: true })).toBe(true);
  expect(selection.toString()).toBe(drafts.context);
  key("Escape");
  expect(selection.isCollapsed).toBe(true);
  expect(undo).not.toHaveBeenCalled();
  selectText(line);
  key("ArrowRight");
  expect(selection.isCollapsed).toBe(true);
  expect(answer).toHaveBeenCalledOnce();
  key("ArrowRight");
  expect(answer).toHaveBeenCalledTimes(2);
  await wait();
});

function clickWithMovement(button: HTMLElement, start: HTMLElement = button) {
  fireEvent.mouseDown(start, { clientX: 20, clientY: 30 });
  fireEvent.mouseMove(button, { clientX: 28, clientY: 30 });
  fireEvent.mouseUp(button, { clientX: 28, clientY: 30 });
  fireEvent.click(button, { detail: 1 });
}

it("lets Send handle its own mouse movement but blocks a drag from card text onto Send", async () => {
  const { ready, answer } = renderQuestions({ open: [drafts] });
  await ready();
  fireEvent.change(field(), { target: { value: "My answer" } });
  const send = card().getByRole("button", { name: "Send" });
  clickWithMovement(send, card().getByText(drafts.context));
  expect(answer).not.toHaveBeenCalled();
  clickWithMovement(send);
  expect(answer).toHaveBeenCalledOnce();
  await wait();
});

it.each(["  echo demo  ", "  echo demo  \n", "echo two\n\n"])("copies and manually selects just the authored code %j", async code => {
  const writeText = vi.fn().mockResolvedValueOnce(undefined).mockRejectedValueOnce(new Error("Denied"));
  Object.defineProperty(navigator, "clipboard", { configurable: true, value: { writeText } });
  const details = ["Before", "", "~~~", code, "~~~", "After"].join("\n");
  const { ready, answer } = renderQuestions({ open: [{ ...limit, details }] });
  await ready();
  fireEvent.click(card().getByRole("button", { name: "Expand" }));
  const button = card().getByRole("button", { name: "Copy code" });
  const status = card().getByRole("status");
  expect(status).toBeEmptyDOMElement();
  drag(180, 0, button);
  clickWithMovement(button);
  await wait();
  expect(writeText).toHaveBeenCalledWith(code);
  expect(button).toHaveAccessibleName("Copied");
  expect(status).toHaveTextContent("Copied");
  await wait(2000);
  expect(button).toHaveAccessibleName("Copy code");
  fireEvent.click(button);
  await wait();
  expect(status).toHaveTextContent("Select the text to copy it.");
  expect(window.getSelection()?.toString()).toBe(code);
  expect(answer).not.toHaveBeenCalled();
});

it("counts Unicode code points against the advertised limit and keeps the draft on storage backlog", async () => {
  const { ready, serve, answer } = renderQuestions();
  await ready();
  await serve({ ...listOf([limit, drafts]), answer_max_chars: 20000 });
  const text = "🌍".repeat(20000);
  fireEvent.change(field(), { target: { value: text + "!" } });
  expect(card().getByText(/Too long by about 1 character/)).toBeVisible();
  key("1");
  expect(answer).not.toHaveBeenCalled();
  fireEvent.change(field(), { target: { value: " " + text + " " } });
  expect(card().getByText(/0 characters left/)).toBeVisible();
  answer.mockRejectedValueOnce(refusal(503, "conversation_backlog"));
  key("1");
  await wait(5000);
  expect(answer).toHaveBeenCalledTimes(1);
  expect(answer.mock.calls[0][2]).toEqual({ choice: 1, text });
  fireEvent.click(screen.getByRole("button", { name: "Show" }));
  expect(field()).toHaveValue(" " + text + " ");
  fireEvent.click(card().getByRole("button", { name: "Try again" }));
  expect(answer.mock.calls[1]).toEqual(answer.mock.calls[0]);
});
