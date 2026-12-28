import { useId, useState } from "react";
import { AttachmentViewer } from "./AttachmentViewer";
import { attachmentSize, AttachmentThumbnail } from "./AttachmentThumbnail";
import { attachmentKind, attachmentTypeLabel, type AttachmentFile, type Preview } from "./attachmentTypes";
import { binarySize } from "./formatNumber";
import { useAttachmentCache } from "./useAttachmentCache";
import { useThumbnail, ViewerThumbnail } from "./ViewerThumbnail";
import "./Attachments.css";

function AttachmentCard({ file, preview, download, onVisible, onOpen, onImageError }: {
  file: AttachmentFile; preview?: Preview; download?: "waiting" | "failed";
  onVisible?: () => void; onOpen: () => void; onImageError: () => void;
}) {
  const card = useThumbnail(onVisible);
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

export type ViewerImage = {
  caption: string;
  src?: string;
  missing: boolean;
  placeholder: string;
  onVisible?: () => void;
  onOpen: () => void;
  onRetry?: () => void;
  onImageError: () => void;
};

export function useAttachmentViewer(files: readonly AttachmentFile[], isMissing: (error: unknown) => boolean, distant = false) {
  const [open, setOpen] = useState<number>();
  const items = useAttachmentCache(files, isMissing, distant && open === undefined);

  function show(index: number) {
    if (!items[index]) return;
    setOpen(index);
    items[index].prepare();
  }

  const viewed = open === undefined ? undefined : items[open];
  const hasImages = viewed && files.some(file => attachmentKind(file.name) === "image");
  const viewer = viewed && open !== undefined && <AttachmentViewer files={files} index={open} preview={viewed.preview}
    thumbnails={hasImages && files.length > 1 && items.map(({ file, preview, onVisible }, index) =>
      <ViewerThumbnail key={file.key} file={file} preview={preview} current={index === open}
        onVisible={onVisible} onOpen={() => show(index)} />)}
    downloading={viewed.downloading} onShow={show} onClose={() => setOpen(undefined)}
    onRetry={viewed.onRetry} onDownload={viewed.onDownload} onImageError={viewed.onImageError} />;

  function image(index: number): ViewerImage {
    const { file, preview, onVisible, onRetry, onImageError } = items[index];
    const missing = preview?.state === "missing";
    const failed = preview?.state === "failed";
    return {
      caption: file.caption || file.name, missing,
      src: preview?.state === "image" ? preview.url : undefined,
      placeholder: missing ? "Image unavailable" : failed ? "Retry" : preview?.state === "none" ? "No preview" : "Loading…",
      onVisible, onImageError, onOpen: () => show(index), onRetry: failed ? onRetry : undefined,
    };
  }

  function card(index: number) {
    const { file, preview, downloading, onVisible, onDownload, onImageError } = items[index];
    return <AttachmentCard file={file} preview={preview} download={downloading} onVisible={onVisible}
      onOpen={attachmentKind(file.name) === "file" ? onDownload : () => show(index)} onImageError={onImageError} />;
  }

  return { viewer, image, card };
}

// Files under one message: a card per file and a viewer over the page for
// images and text. Every other type downloads on click.
export function Attachments({ files, isMissing }: { files: readonly AttachmentFile[]; isMissing: (error: unknown) => boolean }) {
  const { viewer, card } = useAttachmentViewer(files, isMissing);
  return <>
    <ul className="ui-attachments" aria-label="Files">
      {files.map((file, index) => <li key={file.key}>{card(index)}</li>)}
    </ul>
    {viewer}
  </>;
}
