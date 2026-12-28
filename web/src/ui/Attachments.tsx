import { useEffect, useId, useRef, useState } from "react";
import { AttachmentViewer } from "./AttachmentViewer";
import { attachmentSize, AttachmentThumbnail } from "./AttachmentThumbnail";
import { attachmentKind, attachmentTypeLabel, looksBinary, rasterImageType, textPreviewBytes, type AttachmentFile, type Preview } from "./attachmentTypes";
import { binarySize } from "./formatNumber";
import "./Attachments.css";

// Thumbnails share a few request slots across the whole feed.
const thumbnailSlots = 3;
const thumbnailDwellMs = 150;
// A thumbnail keeps the whole file in memory. Larger images, which can come
// from a messenger, the API or an agent, are kept only when opened in the
// viewer. With a recorded size they are not fetched for a thumbnail at all;
// without one, the fetched bytes are dropped.
const thumbnailMaxBytes = 10 * 1024 * 1024;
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

async function readPreview(file: AttachmentFile, signal: AbortSignal, maxBytes = Infinity): Promise<Preview> {
  signal.throwIfAborted();
  const blob = await file.fetch(signal);
  signal.throwIfAborted();
  if (blob.size > maxBytes) return { state: "large", size: blob.size };
  const kind = attachmentKind(file.name);
  if (kind === "image") {
    const type = rasterImageType(await bytes(blob, 16));
    return type ? { state: "image", blob, url: await dataURL(new Blob([blob], { type }), signal) } : { state: "none", blob };
  }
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

function useThumbnail(file: AttachmentFile, preview: Preview | undefined, onVisible: () => void) {
  const card = useRef<HTMLButtonElement>(null);
  const visible = useRef(onVisible);
  visible.current = onVisible;
  const kind = attachmentKind(file.name);
  const interactive = !file.upload && !file.unavailable;
  const wantsThumbnail = interactive && kind === "image" && !preview && (file.size ?? 0) <= thumbnailMaxBytes;

  useEffect(() => {
    const element = card.current;
    if (!wantsThumbnail || !element) return;
    if (typeof IntersectionObserver === "undefined") return visible.current();
    // A card the reader scrolls past, or one the feed shows for a frame while
    // it settles at the latest message, does not load its file.
    let dwell: number | undefined;
    const observer = new IntersectionObserver(entries => {
      window.clearTimeout(dwell);
      if (!entries.at(-1)?.isIntersecting) return;
      dwell = window.setTimeout(() => {
        observer.disconnect();
        visible.current();
      }, thumbnailDwellMs);
    });
    observer.observe(element);
    return () => {
      window.clearTimeout(dwell);
      observer.disconnect();
    };
  }, [wantsThumbnail]);

  return card;
}

function ViewerThumbnail({ file, preview, onVisible, onOpen, current }: {
  file: AttachmentFile; preview?: Preview; onVisible: () => void; onOpen: () => void; current: boolean;
}) {
  const button = useThumbnail(file, preview, onVisible);
  useEffect(() => {
    if (current) button.current?.scrollIntoView?.({ block: "nearest", inline: "nearest" });
  }, [current]);
  return <button ref={button} type="button" data-kind={attachmentKind(file.name)} aria-label={`Show ${file.name}`} aria-current={current || undefined} onClick={onOpen}>
    <AttachmentThumbnail file={file} preview={preview} />
  </button>;
}

function AttachmentCard({ file, preview, download, onVisible, onOpen, onImageError }: {
  file: AttachmentFile; preview?: Preview; download?: "waiting" | "failed";
  onVisible: () => void; onOpen: () => void; onImageError: () => void;
}) {
  const card = useThumbnail(file, preview, onVisible);
  const description = useId();
  const kind = attachmentKind(file.name);
  const unavailable = file.unavailable || preview?.state === "missing";
  const interactive = !file.upload && !unavailable;
  const size = attachmentSize(file, preview);
  const status = file.upload === "uploading" ? "Uploading…" : file.upload ? "Not uploaded" : unavailable ? "File unavailable"
    : download === "waiting" ? "Downloading…" : undefined;
  const content = <>
    <AttachmentThumbnail file={file} preview={preview} onImageError={onImageError} />
    <span className="ui-attachment-text">
      <span className="ui-attachment-name" dir="auto" title={file.name}>{file.name}</span>
      <span className="ui-attachment-meta" id={description}>
        {status ?? attachmentTypeLabel(file.name)}{size !== undefined && <> · <span>{binarySize(size)}</span></>}
      </span>
    </span>
  </>;
  if (!interactive) return <div className="ui-attachment" data-state={file.upload ?? "unavailable"}>{content}</div>;
  return <>
    <button ref={card} type="button" className="ui-attachment" onClick={onOpen} aria-busy={download === "waiting" || undefined}
      aria-label={`${kind === "file" ? "Download" : "Open"} ${file.name}`} aria-describedby={description}>{content}</button>
    {download === "failed" && <span className="ui-attachment-alert" role="alert">Download failed. Try again.</span>}
  </>;
}

// Files under one message: a card per file and a viewer over the page for
// images and text. Every other type downloads on click.
export function Attachments({ files, isMissing }: { files: readonly AttachmentFile[]; isMissing: (error: unknown) => boolean }) {
  const [previews, setPreviews] = useState<ReadonlyMap<string, Preview>>(() => new Map());
  const [downloads, setDownloads] = useState<ReadonlyMap<string, "waiting" | "failed">>(() => new Map());
  const [open, setOpen] = useState<number>();
  const requests = useRef(new Map<string, { controller: AbortController; queued: boolean }>());
  // The file in the viewer, which needs the whole file even when a thumbnail would not keep it.
  const inViewer = useRef<string | undefined>(undefined);

  useEffect(() => {
    const pending = requests.current;
    return () => pending.forEach(({ controller }) => controller.abort());
  }, []);

  const setPreview = (key: string, preview: Preview) => setPreviews(map => new Map(map).set(key, preview));
  const setDownload = (key: string, state?: "waiting" | "failed") => setDownloads(map => {
    const next = new Map(map);
    if (state) next.set(key, state); else next.delete(key);
    return next;
  });

  async function load(file: AttachmentFile, queued: boolean) {
    const current = requests.current.get(file.key);
    if (current && (queued || !current.queued)) return;
    current?.controller.abort();
    const controller = new AbortController();
    requests.current.set(file.key, { controller, queued });
    setPreview(file.key, { state: "loading" });
    let release: (() => void) | undefined;
    try {
      if (queued) release = await thumbnailSlot(controller.signal);
      const preview = await readPreview(file, controller.signal, queued ? thumbnailMaxBytes : undefined);
      if (controller.signal.aborted) return;
      if (preview.state === "large" && inViewer.current === file.key) return void load(file, false);
      setPreview(file.key, preview);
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
    requests.current.set(key, { controller, queued: false });
    setDownload(file.key, "waiting");
    try {
      const blob = await file.fetch(controller.signal);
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

  function show(index: number) {
    const file = files[index];
    if (!file) return;
    setOpen(index);
    inViewer.current = file.key;
    const preview = previews.get(file.key);
    const viewable = attachmentKind(file.name) !== "file" && !file.upload && !file.unavailable;
    // A thumbnail request, queued for a slot or downloading, becomes a direct load without the size cap.
    const thumbnail = requests.current.get(file.key)?.queued;
    if (viewable && (thumbnail || !preview || preview.state === "failed" || preview.state === "large")) void load(file, false);
  }

  function close() {
    setOpen(undefined);
    inViewer.current = undefined;
  }

  const viewed = open === undefined ? undefined : files[open];
  const hasImages = viewed && files.some(file => attachmentKind(file.name) === "image");
  return <>
    <ul className="ui-attachments" aria-label="Files">
      {files.map((file, index) => <li key={file.key}>
        <AttachmentCard file={file} preview={previews.get(file.key)} download={downloads.get(file.key)}
          onVisible={() => void load(file, true)}
          onOpen={() => attachmentKind(file.name) === "file" ? void download(file) : show(index)}
          onImageError={() => notAnImage(file)} />
      </li>)}
    </ul>
    {viewed && open !== undefined && <AttachmentViewer files={files} index={open} preview={previews.get(viewed.key)}
      thumbnails={hasImages && files.length > 1 && files.map((file, index) =>
        <ViewerThumbnail key={file.key} file={file} preview={previews.get(file.key)} current={index === open}
          onVisible={() => void load(file, true)} onOpen={() => show(index)} />)}
      downloading={downloads.get(viewed.key)} onShow={show} onClose={close}
      onRetry={() => void load(viewed, false)} onDownload={() => void download(viewed)}
      onImageError={() => notAnImage(viewed)} />}
  </>;
}
