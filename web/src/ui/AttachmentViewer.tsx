import { IconChevronLeft, IconChevronRight, IconDownload, IconX } from "@tabler/icons-react";
import { useEffect, useRef } from "react";
import { attachmentDescription, AttachmentThumbnail } from "./AttachmentThumbnail";
import { attachmentKind, textPreviewBytes, type AttachmentFile, type Preview } from "./attachmentTypes";
import { Button } from "./Button";
import { Dialog } from "./Dialog";
import { binarySize } from "./formatNumber";
import "./Attachments.css";

type ViewerProps = {
  files: readonly AttachmentFile[];
  index: number;
  preview?: Preview;
  downloading?: "waiting" | "failed";
  onShow: (index: number) => void;
  onClose: () => void;
  onRetry: () => void;
  onDownload: () => void;
  onImageError: () => void;
};

function Stage({ file, preview, downloading, onRetry, onDownload, onImageError }: Omit<ViewerProps, "files" | "index" | "onShow" | "onClose"> & { file: AttachmentFile }) {
  const kind = attachmentKind(file.name);
  const missing = file.unavailable || preview?.state === "missing";
  if (kind !== "file" && !missing && !file.upload && (!preview || preview.state === "loading" || preview.state === "large")) {
    return <p className="ui-attachment-viewer-status" role="status">Loading {file.name}…</p>;
  }
  if (preview?.state === "image") {
    return <img key={preview.url} className="ui-attachment-viewer-image" src={preview.url} alt={file.name} onError={onImageError} />;
  }
  if (preview?.state === "text") {
    return <div className="ui-attachment-viewer-document">
      <pre tabIndex={0} aria-label={`Contents of ${file.name}`}>{preview.text}</pre>
      {preview.truncated && <p className="ui-attachment-viewer-note">
        Only the first {binarySize(textPreviewBytes)} is shown. Download has the full file.
      </p>}
    </div>;
  }
  const message = missing ? "File unavailable"
    : file.upload === "uploading" ? "This file is still uploading."
    : file.upload ? "Not uploaded"
    : preview?.state === "failed" ? "Couldn’t load this file."
    : kind === "image" ? "This file can’t be shown as an image."
    : kind === "text" ? "This file isn’t plain text."
    : "No preview for this file type.";
  const failed = preview?.state === "failed";
  return <div className="ui-attachment-viewer-placeholder">
    <AttachmentThumbnail file={file} size="large" />
    <strong dir="auto">{file.name}</strong>
    <span>{attachmentDescription(file, preview)}</span>
    <p role={failed || missing ? "alert" : undefined}>{message}</p>
    {failed ? <Button onClick={onRetry}>Retry</Button>
      : !missing && !file.upload && <Button onClick={onDownload} disabled={downloading === "waiting"}>
        {downloading === "waiting" ? "Downloading…" : "Download"}
      </Button>}
    {downloading === "failed" && <p role="alert">Download failed. Try again.</p>}
  </div>;
}

export function AttachmentViewer(props: ViewerProps) {
  const { files, index, preview, onShow, onClose, onDownload, downloading } = props;
  const file = files[index];
  const previous = index > 0 ? index - 1 : undefined;
  const next = index < files.length - 1 ? index + 1 : undefined;
  const navigation = useRef({ previous, next, onShow });
  navigation.current = { previous, next, onShow };

  useEffect(() => {
    const step = (event: KeyboardEvent) => {
      if (event.defaultPrevented || event.altKey || event.ctrlKey || event.metaKey) return;
      const target = event.key === "ArrowLeft" ? navigation.current.previous : event.key === "ArrowRight" ? navigation.current.next : undefined;
      if (target === undefined) return;
      event.preventDefault();
      navigation.current.onShow(target);
    };
    window.addEventListener("keydown", step);
    return () => window.removeEventListener("keydown", step);
  }, []);

  const offline = file.upload || file.unavailable || preview?.state === "missing";
  return <Dialog opened onCancel={onClose} cancelOnEscape fullScreen withCloseButton={false} padding={0}
    classNames={{ content: "ui-attachment-viewer", body: "ui-attachment-viewer-body" }}
    attributes={{ content: { "aria-label": file.name } }}>
    <header className="ui-attachment-viewer-header">
      <div className="ui-attachment-viewer-title">
        <strong dir="auto" title={file.name}>{file.name}</strong>
        <span>{attachmentDescription(file, preview)}{files.length > 1 && ` · ${index + 1} of ${files.length}`}</span>
      </div>
      {!offline && <Button appearance="compact" variant="secondary" className="ui-attachment-viewer-download"
        onClick={onDownload} disabled={downloading === "waiting"} aria-label={`Download ${file.name}`}>
        <IconDownload aria-hidden="true" size={18} stroke={1.8} /><span>Download</span>
      </Button>}
      <Button appearance="icon" variant="secondary" touchTarget aria-label="Close" data-autofocus onClick={onClose}>
        <IconX aria-hidden="true" size={20} stroke={1.8} />
      </Button>
    </header>
    <div className="ui-attachment-viewer-stage" data-kind={preview?.state ?? "loading"}
      onClick={event => { if (event.target === event.currentTarget) onClose(); }}>
      <Stage {...props} file={file} />
      {previous !== undefined && <Button appearance="icon" variant="secondary" touchTarget className="ui-attachment-viewer-step"
        data-direction="previous" aria-label="Previous file" onClick={() => onShow(previous)}>
        <IconChevronLeft aria-hidden="true" size={24} stroke={1.8} />
      </Button>}
      {next !== undefined && <Button appearance="icon" variant="secondary" touchTarget className="ui-attachment-viewer-step"
        data-direction="next" aria-label="Next file" onClick={() => onShow(next)}>
        <IconChevronRight aria-hidden="true" size={24} stroke={1.8} />
      </Button>}
    </div>
  </Dialog>;
}
