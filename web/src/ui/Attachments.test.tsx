// @vitest-environment jsdom
import "@testing-library/jest-dom/vitest";
import { MantineProvider } from "@mantine/core";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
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
