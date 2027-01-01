import { IconChevronLeft, IconChevronRight, IconDownload, IconMinus, IconPlus, IconX, IconZoomReset } from "@tabler/icons-react";
import { useEffect, useRef, useState, type ReactNode } from "react";
import { AttachmentPage } from "./AttachmentPage";
import { attachmentDescription, AttachmentThumbnail } from "./AttachmentThumbnail";
import { attachmentKind, textPreviewBytes, type AttachmentFile, type Preview } from "./attachmentTypes";
import { Button } from "./Button";
import { Dialog } from "./Dialog";
import { binarySize } from "./formatNumber";
import { useImageView } from "./useImageView";
import "./Attachments.css";

const zoomInFactor = 1.25;
const zoomOutFactor = 1 / zoomInFactor;

type ViewerProps = {
  files: readonly AttachmentFile[];
  index: number;
  preview?: Preview;
  loadingImage?: { url: string; width: number; height: number };
  thumbnails?: ReactNode;
  downloading?: "waiting" | "failed";
  onShow: (index: number) => void;
  onClose: () => void;
  onRetry: () => void;
  onDownload: () => void;
  onImageError: () => void;
};

function Stage({ file, preview, downloading, onRetry, onDownload, onClose }: Pick<ViewerProps, "preview" | "downloading" | "onRetry" | "onDownload" | "onClose"> & { file: AttachmentFile }) {
  const [silentPage, setSilentPage] = useState<string>();
  const silent = silentPage === file.key;
  const kind = attachmentKind(file.name);
  const missing = file.unavailable || preview?.state === "missing";
  if (kind !== "file" && !missing && !file.upload && (!preview || preview.state === "loading" || preview.state === "large")) {
    return <p className="ui-attachment-viewer-status" role="status">Loading {file.caption || file.name}…</p>;
  }
  if (preview?.state === "text") {
    return <div className="ui-attachment-viewer-document">
      <pre tabIndex={0} aria-label={`Contents of ${file.name}`}>{preview.text}</pre>
      {preview.truncated && <p className="ui-attachment-viewer-note">
        Only the first {binarySize(textPreviewBytes)} is shown. Download has the full file.
      </p>}
    </div>;
  }
  if (preview?.state === "page" && !silent) {
    return <AttachmentPage key={file.key} name={file.name} html={preview.html} onClose={onClose} onSilent={() => setSilentPage(file.key)} />;
  }
  const failed = preview?.state === "failed" || silent;
  const message = missing ? file.caption ? "Image unavailable" : "File unavailable"
    : file.upload === "uploading" ? "This file is still uploading."
    : file.upload ? "Not uploaded"
    : failed ? "Couldn’t load this file."
    : kind === "image" ? "This file can’t be shown as an image."
    : kind === "text" ? "This file isn’t plain text."
    : "No preview for this file type.";
  return <div className="ui-attachment-viewer-placeholder">
    <AttachmentThumbnail file={file} size="large" />
    <strong dir="auto">{file.caption || file.name}</strong>
    <span>{attachmentDescription(file, preview)}</span>
    <p role={failed || missing ? "alert" : undefined}>{message}</p>
    {failed ? <Button onClick={silent ? () => setSilentPage(undefined) : onRetry}>Retry</Button>
      : !missing && !file.upload && <Button onClick={onDownload} disabled={downloading === "waiting"}>
        {downloading === "waiting" ? "Downloading…" : "Download"}
      </Button>}
    {downloading === "failed" && <p role="alert">Download failed. Try again.</p>}
  </div>;
}

export function AttachmentViewer(props: ViewerProps) {
  const { files, index, preview, onShow, onClose, onDownload, downloading } = props;
  const file = files[index];
  const title = file.caption || file.name;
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

  const { loadingImage } = props;
  const image = preview?.state === "image" ? preview : loadingImage;
  const { pane, zoom } = useImageView(direction => {
    const target = direction < 0 ? previous : next;
    if (target !== undefined) onShow(target);
  }, onClose, loadingImage);
  const offline = file.upload || file.unavailable || preview?.state === "missing";
  return <Dialog opened onCancel={onClose} cancelOnEscape fullScreen withCloseButton={false} padding={0}
    classNames={{ content: "ui-attachment-viewer", body: "ui-attachment-viewer-body" }}
    attributes={{ content: { "aria-label": title } }}>
    <header className="ui-attachment-viewer-header">
      <div className="ui-attachment-viewer-title">
        <strong dir="auto" title={title}>{title}</strong>
        <span>{loadingImage && <span role="status">Loading… · </span>}{attachmentKind(file.name) !== "page" ? attachmentDescription(file, preview)
          : file.own ? "Page you sent" : "Page from the agent"}{zoom && ` · ${zoom.dimensions}`}{files.length > 1 && ` · ${index + 1} of ${files.length}`}</span>
      </div>
      {zoom && <div className="ui-image-zoom">
        <Button appearance="icon" variant="secondary" aria-label="Zoom out" disabled={!zoom.canShrink} onClick={() => zoom.change(zoomOutFactor)}>
          <IconMinus size={18} />
        </Button>
        <span>{zoom.percent}%</span>
        <Button appearance="icon" variant="secondary" aria-label="Zoom in" disabled={!zoom.canGrow} onClick={() => zoom.change(zoomInFactor)}>
          <IconPlus size={18} />
        </Button>
        <Button appearance="icon" variant="secondary" aria-label="Fit image" title="Fit image" onClick={zoom.fit}><IconZoomReset size={19} /></Button>
      </div>}
      {!offline && <Button appearance="compact" variant="secondary" className="ui-attachment-viewer-download"
        onClick={onDownload} disabled={downloading === "waiting"} aria-label={`Download ${title}`}>
        <IconDownload aria-hidden="true" size={18} stroke={1.8} /><span>Download</span>
      </Button>}
      <Button appearance="icon" variant="secondary" touchTarget aria-label="Close" data-autofocus onClick={onClose}>
        <IconX aria-hidden="true" size={20} stroke={1.8} />
      </Button>
    </header>
    <div className="ui-attachment-viewer-stage" data-kind={attachmentKind(file.name)}
      onClick={event => { if (event.target === event.currentTarget) onClose(); }}>
      {image ? <div key={file.key} className="ui-image-pane" ref={pane}>
        <img className="ui-attachment-viewer-image" src={image.url} alt={title} draggable={false}
          style={loadingImage && { aspectRatio: `${loadingImage.width} / ${loadingImage.height}` }}
          onError={loadingImage ? undefined : props.onImageError} />
      </div> : <Stage {...props} file={file} />}
      {previous !== undefined && <Button appearance="icon" variant="secondary" touchTarget className="ui-attachment-viewer-step"
        data-direction="previous" aria-label="Previous file" onClick={() => onShow(previous)}>
        <IconChevronLeft aria-hidden="true" size={24} stroke={1.8} />
      </Button>}
      {next !== undefined && <Button appearance="icon" variant="secondary" touchTarget className="ui-attachment-viewer-step"
        data-direction="next" aria-label="Next file" onClick={() => onShow(next)}>
        <IconChevronRight aria-hidden="true" size={24} stroke={1.8} />
      </Button>}
    </div>
    {props.thumbnails && <div className="ui-image-strip">{props.thumbnails}</div>}
  </Dialog>;
}
