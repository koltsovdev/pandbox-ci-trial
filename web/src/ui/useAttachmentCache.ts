import { useEffect, useRef, useState } from "react";
import { attachmentKind, looksBinary, rasterImageType, textPreviewBytes, type AttachmentFile, type Preview } from "./attachmentTypes";

// A thumbnail keeps the whole file in memory. Larger images, which can come
// from a messenger, the API or an agent, are kept only when opened in the
// viewer. With a recorded size they are not fetched for a thumbnail at all;
// without one, the fetched bytes are dropped.
const thumbnailMaxBytes = 10 * 1024 * 1024;

// Thumbnails share a few request slots across the whole feed.
const thumbnailSlots = 3;
let runningThumbnails = 0;
const waitingThumbnails: (() => void)[] = [];

function thumbnailSlot(signal: AbortSignal) {
  return new Promise<() => void>((resolve, reject) => {
    if (signal.aborted) return reject(signal.reason);
    let released = false;
    const release = () => {
      if (released) return;
      released = true;
      runningThumbnails--;
      waitingThumbnails.shift()?.();
    };
    const start = () => {
      signal.removeEventListener("abort", cancel);
      runningThumbnails++;
      resolve(release);
    };
    const cancel = () => {
      const index = waitingThumbnails.indexOf(start);
      if (index >= 0) waitingThumbnails.splice(index, 1);
      reject(signal.reason);
    };
    if (runningThumbnails < thumbnailSlots) return start();
    waitingThumbnails.push(start);
    signal.addEventListener("abort", cancel, { once: true });
  });
}

// The app's Content-Security-Policy admits data: images, not blob: ones.
function dataURL(blob: Blob, signal: AbortSignal) {
  signal.throwIfAborted();
  return new Promise<string>((resolve, reject) => {
    const reader = new FileReader();
    const abort = () => reader.abort();
    reader.onloadend = () => {
      signal.removeEventListener("abort", abort);
      if (signal.aborted) reject(signal.reason);
      else if (typeof reader.result === "string") resolve(reader.result);
      else reject(reader.error ?? new Error("unreadable"));
    };
    reader.readAsDataURL(blob);
    signal.addEventListener("abort", abort, { once: true });
  });
}

async function bytes(blob: Blob, length: number) {
  return new Uint8Array(await blob.slice(0, length).arrayBuffer());
}

type FileRequest = { controller: AbortController; blob?: Promise<Blob>; phase: "queued" | "thumbnail" | "direct" };

async function readPreview(file: AttachmentFile, request: FileRequest): Promise<Preview> {
  const { signal } = request.controller;
  signal.throwIfAborted();
  request.blob = file.fetch(signal);
  const blob = await request.blob;
  signal.throwIfAborted();
  if (request.phase === "thumbnail" && blob.size > thumbnailMaxBytes) return { state: "large", size: blob.size };
  const kind = attachmentKind(file.name);
  if (kind === "image") {
    const type = rasterImageType(await bytes(blob, 16));
    return type ? { state: "image", blob, url: await dataURL(new Blob([blob], { type }), signal) } : { state: "none", blob };
  }
  // Always UTF-8, whatever the page declares: srcdoc takes decoded text.
  if (kind === "page") return { state: "page", blob, html: new TextDecoder().decode(await blob.arrayBuffer()) };
  if (kind === "text") {
    const head = await bytes(blob, textPreviewBytes);
    if (looksBinary(head)) return { state: "none", blob };
    const truncated = blob.size > textPreviewBytes;
    // A cut multibyte character at the end stays out of the shown text.
    return { state: "text", blob, truncated, text: new TextDecoder().decode(head, { stream: truncated }) };
  }
  return { state: "none", blob };
}

function saveFile(blob: Blob, name: string) {
  const url = URL.createObjectURL(blob);
  const link = document.createElement("a");
  link.href = url;
  link.download = name;
  link.click();
  URL.revokeObjectURL(url);
}

/** One cache for the thumbnails and full-screen viewer of a message or question. */
export function useAttachmentCache(isMissing: (error: unknown) => boolean, releasePreviews: boolean, shareDownloads: boolean) {
  const [previews, setPreviews] = useState<ReadonlyMap<string, Preview>>(() => new Map());
  const [downloads, setDownloads] = useState<ReadonlyMap<string, "waiting" | "failed">>(() => new Map());
  const requests = useRef(new Map<string, FileRequest>());

  useEffect(() => {
    const pending = requests.current;
    return () => pending.forEach(({ controller }) => controller.abort());
  }, []);

  // Include reads that finish after the row leaves the viewport. Keep errors and retry buttons.
  useEffect(() => {
    if (!releasePreviews || ![...previews.values()].some(item => "blob" in item)) return;
    setPreviews(current => new Map([...current].filter(([, item]) => !("blob" in item))));
  }, [releasePreviews, previews]);

  const setPreview = (key: string, preview: Preview) => setPreviews(map => new Map(map).set(key, preview));
  const setDownload = (key: string, state?: "waiting" | "failed") => setDownloads(map => {
    const next = new Map(map);
    if (state) next.set(key, state); else next.delete(key);
    return next;
  });

  async function load(file: AttachmentFile, thumbnail: boolean) {
    const current = requests.current.get(file.key);
    if (current && thumbnail) return;
    // Only bypass the queue before a fetch starts. An active request can
    // deliver the full image to the viewer without the thumbnail size cap.
    if (current && current.phase !== "queued") {
      current.phase = "direct";
      return;
    }
    current?.controller.abort();
    const controller = new AbortController();
    const request: FileRequest = { controller, phase: thumbnail ? "queued" : "direct" };
    requests.current.set(file.key, request);
    setPreview(file.key, { state: "loading" });
    let release: (() => void) | undefined;
    try {
      if (thumbnail) {
        release = await thumbnailSlot(controller.signal);
        request.phase = "thumbnail";
      }
      const preview = await readPreview(file, request);
      if (!controller.signal.aborted) setPreview(file.key, preview);
    } catch (error) {
      if (!controller.signal.aborted) setPreview(file.key, { state: isMissing(error) ? "missing" : "failed" });
    } finally {
      release?.();
      if (requests.current.get(file.key)?.controller === controller) requests.current.delete(file.key);
    }
  }

  async function download(file: AttachmentFile) {
    const loaded = previews.get(file.key);
    if (loaded && "blob" in loaded) return saveFile(loaded.blob, file.name);
    // The card stays clickable while its file downloads; one download at a time.
    const key = `${file.key}/download`;
    if (requests.current.has(key)) return;
    const controller = new AbortController();
    requests.current.set(key, { controller, phase: "direct" });
    setDownload(file.key, "waiting");
    try {
      // A question original may still be on its way while the viewer shows a smaller copy.
      const pending = shareDownloads ? requests.current.get(file.key)?.blob : undefined;
      const blob = await (pending ?? file.fetch(controller.signal));
      if (controller.signal.aborted) return;
      saveFile(blob, file.name);
      setDownload(file.key);
    } catch (error) {
      if (controller.signal.aborted) return;
      setDownload(file.key);
      if (isMissing(error)) setPreview(file.key, { state: "missing" });
      else setDownload(file.key, "failed");
    } finally {
      if (requests.current.get(key)?.controller === controller) requests.current.delete(key);
    }
  }

  // The bytes started like a raster image but the browser could not decode it.
  function notAnImage(file: AttachmentFile) {
    setPreviews(map => {
      const preview = map.get(file.key);
      return preview?.state === "image" ? new Map(map).set(file.key, { state: "none", blob: preview.blob }) : map;
    });
  }

  return (file: AttachmentFile) => {
    const preview = previews.get(file.key);
    const kind = attachmentKind(file.name);
    const available = !file.upload && !file.unavailable;
    const thumbnail = available && kind === "image" && !preview && (file.size ?? 0) <= thumbnailMaxBytes;
    return {
      file, preview, downloading: downloads.get(file.key),
      onVisible: thumbnail ? () => void load(file, true) : undefined,
      prepare() {
        if (available && kind !== "file" && (!preview || preview.state === "loading" || preview.state === "failed" || preview.state === "large")) {
          void load(file, false);
        }
      },
      onRetry: () => void load(file, false),
      onDownload: () => void download(file),
      onImageError: () => notAnImage(file),
    };
  };
}
