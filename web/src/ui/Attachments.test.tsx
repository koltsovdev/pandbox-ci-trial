// @vitest-environment jsdom
import "@testing-library/jest-dom/vitest";
import { MantineProvider } from "@mantine/core";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { Attachments } from "./Attachments";
import type { AttachmentFile } from "./attachmentTypes";

const png = Uint8Array.from([0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 0, 0, 0, 13, 0x49, 0x48, 0x44, 0x52]);

// Cards come into view only when a test says so, as IntersectionObserver reports them.
const observed = new Map<Element, (entries: Partial<IntersectionObserverEntry>[]) => void>();
const inView = (element: Element, isIntersecting = true) => act(() => observed.get(element)?.([{ isIntersecting, target: element }]));

beforeEach(() => {
  vi.stubGlobal("matchMedia", () => ({ matches: false, addEventListener: vi.fn(), removeEventListener: vi.fn() }));
  vi.stubGlobal("IntersectionObserver", class {
    constructor(private readonly report: (entries: Partial<IntersectionObserverEntry>[]) => void) {}
    observe(element: Element) { observed.set(element, this.report); }
    disconnect() { for (const [element, report] of observed) if (report === this.report) observed.delete(element); }
  });
});

afterEach(() => {
  // Unmounting aborts every request, which frees the shared thumbnail slots for the next test.
  cleanup();
  observed.clear();
  vi.useRealTimers();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

/** Files whose fetches stay pending until the test settles them. */
function heldFiles(names: string[], sizes: Record<string, number> = {}, contents: Record<string, BlobPart[]> = {}) {
  const pending = new Map<string, () => void>();
  const fetched: string[] = [];
  const files = names.map((name): AttachmentFile => ({
    key: name, name, size: sizes[name],
    fetch: signal => new Promise<Blob>((resolve, reject) => {
      fetched.push(name);
      pending.set(name, () => resolve(new Blob(contents[name] ?? [png])));
      signal.addEventListener("abort", () => reject(signal.reason), { once: true });
    }),
  }));
  // Async, so the act environment stays on until the update settles.
  const settle = (name: string) => act(async () => { pending.get(name)!(); });
  return { files, fetched, settle };
}

const show = (files: AttachmentFile[]) => render(<MantineProvider env="test"><Attachments files={files} isMissing={() => false} /></MantineProvider>);
const card = (name: string) => screen.getByRole("button", { name: `Open ${name}` });
const wait = (milliseconds: number) => act(() => new Promise(resolve => setTimeout(resolve, milliseconds)));
// Past the cards' 150 ms in view.
const bringIntoView = async (names: string[]) => {
  for (const name of names) inView(card(name));
  await wait(200);
};

it("aborts a pending image read when the attachments unmount", async () => {
  const readAsDataURL = FileReader.prototype.readAsDataURL;
  const started = new Promise<FileReader>(resolve => {
    vi.spyOn(FileReader.prototype, "readAsDataURL").mockImplementation(function (this: FileReader, blob) {
      readAsDataURL.call(this, blob);
      resolve(this);
    });
  });
  const { unmount } = show([{ key: "pending", name: "pending.png", fetch: async () => new Blob([png]) }]);
  inView(card("pending.png"));
  const loaded = vi.fn();
  const aborted = vi.fn();
  await act(async () => {
    const reader = await started;
    expect(reader.readyState).toBe(FileReader.LOADING);
    reader.addEventListener("load", loaded);
    reader.addEventListener("abort", aborted);
    const ended = new Promise(resolve => reader.addEventListener("loadend", resolve, { once: true }));
    unmount();
    await ended;
  });

  expect(loaded).not.toHaveBeenCalled();
  expect(aborted).toHaveBeenCalledOnce();
  expect((await started).result).toBeNull();
});

it("loads a thumbnail only after its card stays in view for 150 ms", async () => {
  vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
  const { files, fetched } = heldFiles(["one.png", "two.png"]);
  show(files);
  expect(fetched).toEqual([]);
  // A card that scrolls past in under 150 ms does not load.
  inView(card("one.png"));
  await act(() => vi.advanceTimersByTimeAsync(100));
  inView(card("one.png"), false);
  await act(() => vi.advanceTimersByTimeAsync(500));
  expect(fetched).toEqual([]);
  inView(card("two.png"));
  await act(() => vi.advanceTimersByTimeAsync(149));
  expect(fetched).toEqual([]);
  await act(() => vi.advanceTimersByTimeAsync(1));
  expect(fetched).toEqual(["two.png"]);
});

it("runs at most three thumbnail requests at once across the feed", async () => {
  const names = ["a.png", "b.png", "c.png", "d.png", "e.png"];
  const { files, fetched, settle } = heldFiles(names);
  show(files);
  await bringIntoView(names);
  expect(fetched).toEqual(["a.png", "b.png", "c.png"]);
  await settle("b.png");
  await waitFor(() => expect(fetched).toEqual(["a.png", "b.png", "c.png", "d.png"]));
  await settle("a.png");
  await waitFor(() => expect(fetched).toHaveLength(5));
  await waitFor(() => expect(card("a.png").querySelector("img")?.getAttribute("src")).toMatch(/^data:image\/png;base64,/));
});

it("frees the slot of a waiting thumbnail whose card goes away", async () => {
  const running = heldFiles(["a.png", "b.png", "c.png"]);
  const gone = heldFiles(["gone.png"]);
  const next = heldFiles(["next.png"]);
  show(running.files);
  await bringIntoView(["a.png", "b.png", "c.png"]);
  const removed = show(gone.files);
  await bringIntoView(["gone.png"]);
  show(next.files);
  await bringIntoView(["next.png"]);
  removed.unmount();
  await running.settle("a.png");
  await waitFor(() => expect(next.fetched).toEqual(["next.png"]));
  expect(gone.fetched).toEqual([]);
  // The slots add up again: the last two free ones take the next two cards.
  const later = heldFiles(["x.png", "y.png"]);
  await running.settle("b.png");
  await running.settle("c.png");
  show(later.files);
  await bringIntoView(["x.png", "y.png"]);
  expect(later.fetched).toEqual(["x.png", "y.png"]);
});

it("does not load a thumbnail for an image over 10 MiB until it is opened", async () => {
  const limit = 10 * 1024 * 1024;
  const { files, fetched, settle } = heldFiles(["large.png", "edge.png"], { "large.png": limit + 1, "edge.png": limit });
  show(files);
  await bringIntoView(["edge.png"]);
  inView(card("large.png"));
  await wait(400);
  expect(fetched).toEqual(["edge.png"]);
  expect(card("large.png")).toHaveAccessibleDescription("PNG · 10 MiB");
  fireEvent.click(card("large.png"));
  expect(fetched).toEqual(["edge.png", "large.png"]);
  await settle("large.png");
  const viewer = within(screen.getByRole("dialog"));
  await waitFor(() => expect(viewer.getByRole("img", { name: "large.png" }).getAttribute("src")).toMatch(/^data:image\/png;base64,/));
});

it("keeps no thumbnail bytes for an image over 10 MiB whose size was not recorded", async () => {
  const { files, fetched, settle } = heldFiles(["large.png"], {}, { "large.png": [png, new Uint8Array(10 * 1024 * 1024 + 1 - png.length)] });
  const read = vi.spyOn(FileReader.prototype, "readAsDataURL");
  show(files);
  await bringIntoView(["large.png"]);
  await settle("large.png");
  // The card shows its type tile and the size of the bytes it dropped.
  await waitFor(() => expect(card("large.png")).toHaveAccessibleDescription("PNG · 10 MiB"));
  expect(card("large.png").querySelector("img")).toBeNull();
  expect(read).not.toHaveBeenCalled();
  // Nothing was kept, so the viewer fetches the file again.
  fireEvent.click(card("large.png"));
  expect(fetched).toEqual(["large.png", "large.png"]);
  await settle("large.png");
  const viewer = within(screen.getByRole("dialog"));
  await waitFor(() => expect(viewer.getByRole("img", { name: "large.png" }).getAttribute("src")).toMatch(/^data:image\/png;base64,/));
});

it("opens an image whose thumbnail waits for a slot without waiting for the others", async () => {
  const running = heldFiles(["a.png", "b.png", "c.png"]);
  const queued = heldFiles(["d.png"]);
  show(running.files);
  await bringIntoView(["a.png", "b.png", "c.png"]);
  show(queued.files);
  await bringIntoView(["d.png"]);
  expect(queued.fetched).toEqual([]);
  fireEvent.click(card("d.png"));
  expect(queued.fetched).toEqual(["d.png"]);
  await queued.settle("d.png");
  const viewer = within(screen.getByRole("dialog"));
  await waitFor(() => expect(viewer.getByRole("img", { name: "d.png" }).getAttribute("src")).toMatch(/^data:image\/png;base64,/));
  expect(viewer.queryByText(/^Loading/)).toBeNull();
});

it("shares a thumbnail download with the viewer when opened before it finishes", async () => {
  const { files, fetched, settle } = heldFiles(["chat.png"]);
  show(files);
  await bringIntoView(["chat.png"]);
  expect(fetched).toEqual(["chat.png"]);
  fireEvent.click(card("chat.png"));
  await settle("chat.png");
  await within(screen.getByRole("dialog")).findByRole("img", { name: "chat.png" });
  expect(fetched).toEqual(["chat.png"]);
});

it("shows an unsized image over 10 MiB opened while its thumbnail downloads", async () => {
  const large = [png, new Uint8Array(10 * 1024 * 1024 + 1 - png.length)];
  const { files, fetched, settle } = heldFiles(["large.png"], {}, { "large.png": large });
  show(files);
  await bringIntoView(["large.png"]);
  expect(fetched).toEqual(["large.png"]);
  fireEvent.click(card("large.png"));
  await settle("large.png");
  const viewer = within(screen.getByRole("dialog"));
  await waitFor(() => expect(viewer.getByRole("img", { name: "large.png" }).getAttribute("src")).toMatch(/^data:image\/png;base64,/));
  expect(viewer.queryByText(/^Loading/)).toBeNull();
  expect(fetched).toEqual(["large.png"]);
});

it("downloads a file once when its card is clicked again during the download", async () => {
  const { files, fetched, settle } = heldFiles(["report.pdf"]);
  const saved: string[] = [];
  vi.stubGlobal("URL", Object.assign(Object.create(URL), { createObjectURL: () => "blob:saved", revokeObjectURL: vi.fn() }));
  vi.spyOn(HTMLAnchorElement.prototype, "click").mockImplementation(function (this: HTMLAnchorElement) { saved.push(this.download); });
  show(files);
  const download = screen.getByRole("button", { name: "Download report.pdf" });
  fireEvent.click(download);
  fireEvent.click(download);
  expect(download).toHaveAccessibleDescription("Downloading…");
  expect(fetched).toEqual(["report.pdf"]);
  await settle("report.pdf");
  await waitFor(() => expect(saved).toEqual(["report.pdf"]));
  expect(fetched).toEqual(["report.pdf"]);
});

it.each(["report.html", "Report.HTM", "plan.md", "main.go", "build.log"])("opens %s from the card and saves it with the button beside it", async name => {
  const { files, fetched, settle } = heldFiles([name], { [name]: 2048 }, { [name]: ["<p>Hi"] });
  const saved: string[] = [];
  vi.stubGlobal("URL", Object.assign(Object.create(URL), { createObjectURL: () => "blob:saved", revokeObjectURL: vi.fn() }));
  vi.spyOn(HTMLAnchorElement.prototype, "click").mockImplementation(function (this: HTMLAnchorElement) { saved.push(this.download); });
  show(files);
  const open = card(name);
  const download = screen.getByRole("button", { name: `Download ${name}` });
  expect(open).toHaveTextContent("Open · 2 KiB");
  expect(open).toHaveAccessibleDescription("2 KiB");
  // Two buttons side by side, in the order of Tab.
  expect(open.contains(download)).toBe(false);
  expect(within(screen.getByRole("list", { name: "Files" })).getAllByRole("button")).toEqual([open, download]);

  fireEvent.click(download);
  fireEvent.click(download);
  expect(open).toHaveTextContent("Downloading… · 2 KiB");
  expect(download).toHaveAttribute("aria-disabled", "true");
  expect(open).toBeEnabled();
  expect(screen.queryByRole("dialog")).toBeNull();
  await settle(name);
  await waitFor(() => expect(saved).toEqual([name]));
  expect(fetched).toEqual([name]);
  expect(download).not.toHaveAttribute("aria-disabled");
});

describe("a page", () => {
  const inDialog = () => within(screen.getByRole("dialog"));
  const frame = () => screen.getByRole("dialog").querySelector("iframe")!;

  /** Loads the frame as page-viewer.html does and returns what it was given. */
  async function start() {
    const post = vi.spyOn(frame().contentWindow!, "postMessage").mockImplementation(() => {});
    fireEvent.load(frame());
    const [message, target, ports] = post.mock.calls[0] as unknown as [{ html: string; title: string }, string, MessagePort[]];
    // A second load of the frame gets nothing.
    fireEvent.load(frame());
    expect(post).toHaveBeenCalledOnce();
    const say = async (word: unknown) => {
      ports[0].postMessage(word);
      await wait(20);
    };
    return { message, target, say };
  }

  it("says when a download failed and offers no button for a file that is gone", async () => {
    let gone = false;
    const file: AttachmentFile = { key: "report", name: "report.html", size: 10, fetch: async () => { throw new Error(gone ? "gone" : "offline"); } };
    render(<MantineProvider env="test"><Attachments files={[file]} isMissing={error => (error as Error).message === "gone"} /></MantineProvider>);
    fireEvent.click(screen.getByRole("button", { name: "Download report.html" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("Download failed. Try again.");
    expect(card("report.html")).toHaveTextContent("Open · 10 B");
    gone = true;
    fireEvent.click(screen.getByRole("button", { name: "Download report.html" }));
    expect(await screen.findByText(/File unavailable/)).toBeInTheDocument();
    expect(screen.queryByRole("button")).toBeNull();
    expect(screen.queryByRole("alert")).toBeNull();
  });

  it("gives the text to a closed frame once and hears only its three words", async () => {
    const listen = vi.spyOn(window, "addEventListener");
    // A byte order mark goes, a broken byte is replaced.
    const { files, settle } = heldFiles(["report.html"], {}, { "report.html": [Uint8Array.from([0xef, 0xbb, 0xbf, 0xc3, 0xa9, 0xff])] });
    show(files);
    fireEvent.click(card("report.html"));
    expect(inDialog().getByRole("status")).toHaveTextContent("Loading report.html…");
    expect(inDialog().getByText("Page from the agent")).toBeInTheDocument();
    await settle("report.html");
    await waitFor(() => expect(frame()).not.toBeNull());
    expect(frame()).toHaveAttribute("src", "/page-viewer.html");
    expect(frame()).toHaveAttribute("sandbox", "allow-scripts");
    expect(frame()).toHaveAttribute("title", "report.html");
    const { message, target, say } = await start();
    expect(message).toEqual({ html: "\u00e9\ufffd", title: "report.html" });
    expect(target).toBe("*");
    expect(listen.mock.calls.filter(([type]) => type === "message")).toEqual([]);

    const note = "Internet is off for this page, so parts of it may be missing. Download has the full file.";
    await say("ready");
    await say({ word: "blocked" });
    await say("<b>other</b>");
    expect(screen.queryByText(note)).toBeNull();
    await say("blocked");
    await say("blocked");
    expect(inDialog().getAllByText(note)).toHaveLength(1);
    await say("escape");
    expect(screen.queryByRole("dialog")).toBeNull();
  });

  it("offers Retry when the page does not start in ten seconds", async () => {
    show([{ key: "report", name: "report.html", own: true, fetch: async () => new Blob(["<p>Hi"]) }]);
    vi.useFakeTimers({ shouldAdvanceTime: true });
    fireEvent.click(card("report.html"));
    await waitFor(() => expect(frame()).not.toBeNull());
    expect(inDialog().getByText("Page you sent")).toBeInTheDocument();
    act(() => { vi.advanceTimersByTime(9_000); });
    expect(frame()).not.toBeNull();
    act(() => { vi.advanceTimersByTime(1_100); });
    expect(frame()).toBeNull();
    expect(inDialog().getByRole("alert")).toHaveTextContent("Couldn’t load this file.");

    fireEvent.click(inDialog().getByRole("button", { name: "Retry" }));
    const { say } = await start();
    await say("ready");
    act(() => { vi.advanceTimersByTime(20_000); });
    expect(frame()).not.toBeNull();
    expect(inDialog().queryByRole("alert")).toBeNull();
  });
});

// Supply the dimensions and pointer capture that a browser gives the stage.
async function loadImage(name: string, width: number, height: number) {
  const image = await within(screen.getByRole("dialog")).findByRole("img", { name });
  const pane = image.parentElement!;
  Object.defineProperties(image, { naturalWidth: { value: width }, naturalHeight: { value: height } });
  Object.defineProperties(pane, { clientWidth: { value: 600, configurable: true }, clientHeight: { value: 400 } });
  pane.setPointerCapture = vi.fn();
  fireEvent.load(image);
  return { image, pane };
}

const control = (name: string) => within(screen.getByRole("dialog")).getByRole("button", { name });
function doubleTap(target: HTMLElement) {
  for (let i = 0; i < 2; i++) {
    fireEvent.pointerDown(target, { pointerId: 1, button: 0, clientX: 200, clientY: 100 });
    fireEvent.pointerUp(target, { pointerId: 1, clientX: 200, clientY: 100 });
  }
}

it("fits images, resets zoom across files and makes a mixed message navigable from the strip", async () => {
  const { files, settle } = heldFiles(["a.png", "notes.txt", "b.png"], {}, { "notes.txt": ["Plain text"] });
  show(files);
  fireEvent.click(card("a.png"));
  await settle("a.png");
  const { image, pane } = await loadImage("a.png", 1000, 800);
  expect(image.style.width).toBe("500px");
  expect(screen.getByText(/1000 × 800 · 1 of 3/)).toBeVisible();
  expect(control("Zoom out")).toBeDisabled();
  fireEvent.click(control("Zoom in"));
  expect(image.style.width).toBe("625px");
  fireEvent.click(control("Zoom out"));
  doubleTap(image);
  expect(screen.getByText("100%")).toBeVisible();
  doubleTap(image);
  expect(screen.getByText("50%")).toBeVisible();
  fireEvent.wheel(pane, { deltaY: -120 });
  expect(image.style.width).toBe("500px");
  expect(fireEvent.wheel(pane, { ctrlKey: true, deltaY: -120 })).toBe(false);
  expect(parseFloat(image.style.width)).toBeGreaterThan(500);
  fireEvent.click(control("Show notes.txt"));
  await settle("notes.txt");
  expect(await screen.findByText("Plain text")).toBeVisible();
  expect(screen.queryByRole("button", { name: "Zoom in" })).toBeNull();
  fireEvent.click(control("Show b.png"));
  await settle("b.png");
  const small = await loadImage("b.png", 200, 100);
  expect(small.image.style.width).toBe("200px");
  expect(control("Show b.png")).toHaveAttribute("aria-current", "true");
  doubleTap(small.image);
  expect(small.image.style.width).toBe("400px");
});

it("opens tall images at the top, pans after a pinch and only swipes between files at fit", async () => {
  const { files, settle } = heldFiles(["tall.png", "next.png"]);
  show(files);
  fireEvent.click(card("tall.png"));
  await settle("tall.png");
  const { image, pane } = await loadImage("tall.png", 1200, 3600);
  expect(image.style.width).toBe("600px");
  expect(pane.scrollTop).toBe(0);
  const point = (pointerId: number, clientX: number) => ({ button: 0, pointerId, clientX, clientY: 100 });
  const touches = (...xs: number[]) => {
    const points = xs.map((clientX, identifier) => ({ identifier, clientX, clientY: 100, target: image }));
    return { touches: points, changedTouches: points };
  };
  fireEvent.touchStart(image, touches(100));
  fireEvent.touchStart(image, touches(100, 200));
  fireEvent.touchMove(image, touches(100, 300));
  fireEvent.touchEnd(image, { ...touches(100, 300), touches: [] });
  expect(image.style.width).toBe("1200px");
  const swipe = () => {
    fireEvent.touchStart(image, touches(300));
    fireEvent.touchMove(image, touches(100));
    fireEvent.touchEnd(image, { ...touches(100), touches: [] });
  };
  swipe();
  expect(control("Show tall.png")).toHaveAttribute("aria-current", "true");
  const left = pane.scrollLeft;
  fireEvent.pointerDown(pane, point(1, 300));
  fireEvent.pointerMove(pane, point(1, 100));
  fireEvent.pointerUp(pane, point(1, 100));
  expect(pane.scrollLeft).toBe(left + 200);
  expect(control("Show tall.png")).toHaveAttribute("aria-current", "true");
  fireEvent.click(control("Fit image"));
  swipe();
  expect(screen.getByRole("dialog", { name: "next.png" })).toBeVisible();
});

it("keeps the current image when a vertical scroll ends sideways", async () => {
  const { files, settle } = heldFiles(["tall.png", "next.png"]);
  show(files);
  fireEvent.click(card("tall.png"));
  await settle("tall.png");
  const { image, pane } = await loadImage("tall.png", 1200, 3600);
  const touch = (clientX: number, clientY: number) => {
    const points = [{ clientX, clientY, identifier: 0, target: image }];
    return { touches: points, changedTouches: points };
  };
  fireEvent.touchStart(image, touch(160, 160));
  fireEvent.touchMove(image, touch(160, 120));
  pane.scrollTop = 40;
  fireEvent.touchEnd(image, { ...touch(100, 130), touches: [] });
  expect(control("Show tall.png")).toHaveAttribute("aria-current", "true");
  expect(pane.scrollTop).toBe(40);

  fireEvent.touchStart(image, touch(160, 160));
  fireEvent.touchMove(image, touch(100, 160));
  fireEvent.touchEnd(image, { ...touch(100, 160), touches: [] });
  expect(screen.getByRole("dialog", { name: "next.png" })).toBeVisible();
});

it("closes on a stationary backdrop click before the original has dimensions", async () => {
  const { files, settle } = heldFiles(["only.png"]);
  show(files);
  fireEvent.click(card("only.png"));
  await settle("only.png");
  const image = await within(screen.getByRole("dialog")).findByRole("img", { name: "only.png" });
  const pane = image.parentElement!;
  pane.setPointerCapture = vi.fn();
  const point = { pointerId: 1, button: 0, clientX: 10, clientY: 10 };
  fireEvent.pointerDown(pane, point);
  fireEvent.pointerUp(pane, { ...point, clientX: 30 });
  expect(screen.getByRole("dialog")).toBeVisible();
  fireEvent.pointerDown(pane, point);
  fireEvent.pointerUp(pane, point);
  expect(screen.queryByRole("dialog")).toBeNull();
});

it("suppresses the follow-up click only when a tap dismisses the viewer", async () => {
  const { files, settle } = heldFiles(["only.png"]);
  show(files);
  fireEvent.click(card("only.png"));
  await settle("only.png");
  const { image, pane } = await loadImage("only.png", 100, 80);
  const tap = (target: HTMLElement) => {
    const point = { target, clientX: 10, clientY: 10 };
    fireEvent.touchStart(target, { touches: [point], changedTouches: [point] });
    return fireEvent.touchEnd(target, { touches: [], changedTouches: [point], cancelable: true });
  };
  expect(tap(image)).toBe(true);
  expect(tap(pane)).toBe(false);
  expect(screen.queryByRole("dialog")).toBeNull();
});

it("omits the strip for a single image", async () => {
  const { files, settle } = heldFiles(["only.png"]);
  show(files);
  fireEvent.click(card("only.png"));
  await settle("only.png");
  await loadImage("only.png", 100, 80);
  expect(screen.queryByRole("button", { name: "Show only.png" })).toBeNull();
});

it("fits a cached phone screenshot on every open through the real dialog portal", async () => {
  const { files, settle, fetched } = heldFiles(["phone.png"]);
  render(<MantineProvider><Attachments files={files} isMissing={() => false} /></MantineProvider>);
  await bringIntoView(["phone.png"]);
  await settle("phone.png");
  await waitFor(() => expect(card("phone.png").querySelector("img")).toBeTruthy());
  for (let i = 0; i < 2; i++) {
    fireEvent.click(card("phone.png"));
    await screen.findByRole("dialog");
    const { image } = await loadImage("phone.png", 900, 2100);
    expect(parseFloat(image.style.width)).toBeCloseTo(900 * (400 / 2100));
    fireEvent.click(control("Zoom in"));
    fireEvent.click(control("Close"));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
  }
  expect(fetched).toEqual(["phone.png"]);
});

it("keeps the same row of a tall image in view on resize and closes on a stationary background press", async () => {
  let resize!: () => void;
  vi.stubGlobal("ResizeObserver", class {
    constructor(callback: () => void) { resize = callback; }
    observe() {}
    disconnect() {}
  });
  const { files, settle } = heldFiles(["page.png"]);
  show(files);
  fireEvent.click(card("page.png"));
  await settle("page.png");
  const { pane, image } = await loadImage("page.png", 1200, 3600);
  pane.scrollTop = 500;
  Object.defineProperty(pane, "clientWidth", { value: 300 });
  act(() => resize());
  expect(image.style.width).toBe("300px");
  expect(pane.scrollTop).toBe(250);
  const press = { pointerId: 1, button: 0, clientY: 100 };
  fireEvent.pointerDown(pane, press);
  fireEvent.pointerMove(pane, { ...press, clientY: 200 });
  fireEvent.pointerUp(pane, press);
  expect(screen.getByRole("dialog")).toBeVisible();
  fireEvent.pointerDown(pane, press);
  fireEvent.pointerUp(pane, press);
  expect(screen.queryByRole("dialog")).toBeNull();
});
