import { IconDownload } from "@tabler/icons-react";
import { useId, useState } from "react";
import { AttachmentViewer } from "./AttachmentViewer";
import { attachmentSize, AttachmentThumbnail } from "./AttachmentThumbnail";
import { attachmentKind, attachmentTypeLabel, type AttachmentFile, type Preview } from "./attachmentTypes";
import { Button } from "./Button";
import { binarySize } from "./formatNumber";
import { isTallImage } from "./useImageView";
import { useAttachmentCache } from "./useAttachmentCache";
import { useThumbnail, ViewerThumbnail } from "./ViewerThumbnail";
import "./Attachments.css";

function AttachmentCard({ file, preview, download, onVisible, onOpen, onDownload, onImageError }: {
  file: AttachmentFile; preview?: Preview; download?: "waiting" | "failed";
  onVisible?: () => void; onOpen: () => void; onDownload: () => void; onImageError: () => void;
}) {
  const card = useThumbnail(onVisible);
  const description = useId();
  const kind = attachmentKind(file.name);
  const unavailable = file.unavailable || preview?.state === "missing";
  const interactive = !file.upload && !unavailable;
  const size = attachmentSize(file, preview);
  const status = file.upload === "uploading" ? "Uploading…" : file.upload ? "Not uploaded" : unavailable ? "File unavailable"
    : download === "waiting" ? "Downloading…" : undefined;
  const downloading = download === "waiting";
  // An image shows itself; what else opens says so and has a button to save it.
  const opens = interactive && (kind === "page" || kind === "text");
  const content = <>
    <AttachmentThumbnail file={file} preview={preview} onImageError={onImageError} />
    <span className="ui-attachment-text">
      <span className="ui-attachment-name" dir="auto" title={file.name}>{file.name}</span>
      <span className="ui-attachment-meta" id={description}>
        {/* The button's name already says Open. */}
        {!status && opens ? <span aria-hidden="true"><b>Open</b>{size !== undefined && " · "}</span>
          : <>{status ?? attachmentTypeLabel(file.name)}{size !== undefined && " · "}</>}
        {size !== undefined && <span>{binarySize(size)}</span>}
      </span>
    </span>
  </>;
  if (!interactive) return <div className="ui-attachment" data-state={file.upload ?? "unavailable"}>{content}</div>;
  const main = <button ref={card} type="button" className="ui-attachment" onClick={onOpen} aria-busy={downloading && !opens || undefined}
    aria-label={`${kind === "file" ? "Download" : "Open"} ${file.name}`} aria-describedby={description}>{content}</button>;
  return <>
    {opens ? <div className="ui-attachment-pair">
      {main}
      {/* Not disabled while it saves, so it keeps the focus. A second press does nothing. */}
      <Button appearance="icon" variant="secondary" aria-label={`Download ${file.name}`} title="Download"
        aria-disabled={downloading || undefined} onClick={onDownload}>
        <IconDownload aria-hidden="true" size={18} stroke={1.8} />
      </Button>
    </div> : main}
    {download === "failed" && <span className="ui-attachment-alert" role="alert">Download failed. Try again.</span>}
  </>;
}

export type ViewerImage = {
  caption: string;
  src?: string;
  missing: boolean;
  loading: boolean;
  placeholder: string;
  onVisible?: () => void;
  onOpen: () => void;
  onRetry?: () => void;
  onImageError: () => void;
};

type ImagePreviews = {
  file: (index: number, size: "card" | "thumb") => AttachmentFile;
  images: readonly { width: number; height: number }[];
};

export function useAttachmentViewer(files: readonly AttachmentFile[], isMissing: (error: unknown) => boolean,
  distant = false, previews?: ImagePreviews) {
  const [open, setOpen] = useState<number>();
  const cached = useAttachmentCache(isMissing, distant && open === undefined, Boolean(previews));
  const items = files.map((file, i) => {
    const original = cached(file);
    if (!previews) return { original, card: original, thumb: original };
    const card = cached(previews.file(i, "card"));
    const thumb = cached(previews.file(i, "thumb"));
    // The server only substitutes strictly smaller copies. An equal size identifies the original.
    const full = [card, thumb].find(({ preview }) => preview && "blob" in preview && preview.blob.size === file.size);
    if (full) return { original: full, card: full, thumb: full };
    const { width, height } = previews.images[i];
    const copy = card.preview?.state === "image" ? card.preview
      : thumb.preview?.state === "image" && !isTallImage(width, height) ? thumb.preview : undefined;
    return {
      original, card, thumb: thumb.preview || !card.preview ? thumb : card,
      loadingImage: copy && original.preview?.state === "loading" ? { url: copy.url, width, height } : undefined,
    };
  });

  function show(index: number) {
    if (!items[index]) return;
    setOpen(index);
    items[index].original.prepare();
  }

  const viewed = open === undefined ? undefined : items[open].original;
  const hasImages = viewed && files.some(file => attachmentKind(file.name) === "image");
  const viewer = viewed && open !== undefined && <AttachmentViewer files={files} index={open} preview={viewed.preview}
    loadingImage={items[open].loadingImage}
    thumbnails={hasImages && files.length > 1 && items.map(({ thumb: { file, preview, onVisible } }, index) =>
      <ViewerThumbnail key={file.key} file={file} preview={preview} current={index === open}
        onVisible={onVisible} onOpen={() => show(index)} />)}
    downloading={viewed.downloading} onShow={show} onClose={() => setOpen(undefined)}
    onRetry={viewed.onRetry} onDownload={viewed.onDownload} onImageError={viewed.onImageError} />;

  function image(index: number, large: boolean): ViewerImage {
    const { file, preview, onVisible, onRetry, onImageError } = large ? items[index].card : items[index].thumb;
    const missing = preview?.state === "missing";
    const failed = preview?.state === "failed";
    return {
      caption: file.caption || file.name, missing, loading: !preview || preview.state === "loading",
      src: preview?.state === "image" ? preview.url : undefined,
      placeholder: missing ? "Image unavailable" : failed ? "Retry" : preview?.state === "none" ? "No preview" : "Loading…",
      onVisible, onImageError, onOpen: () => show(index), onRetry: failed ? onRetry : undefined,
    };
  }

  function card(index: number) {
    const { file, preview, downloading, onVisible, onDownload, onImageError } = items[index].original;
    return <AttachmentCard file={file} preview={preview} download={downloading} onVisible={onVisible}
      onOpen={attachmentKind(file.name) === "file" ? onDownload : () => show(index)} onDownload={onDownload} onImageError={onImageError} />;
  }

  return { viewer, image, card };
}

// Files under one message: a card per file and a viewer over the page for
// images, text and pages. Every other type downloads on click.
export function Attachments({ files, isMissing }: { files: readonly AttachmentFile[]; isMissing: (error: unknown) => boolean }) {
  const { viewer, card } = useAttachmentViewer(files, isMissing);
  return <>
    <ul className="ui-attachments" aria-label="Files">
      {files.map((file, index) => <li key={file.key}>{card(index)}</li>)}
    </ul>
    {viewer}
  </>;
}
