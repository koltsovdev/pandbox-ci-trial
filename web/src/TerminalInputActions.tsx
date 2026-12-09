import { type ChangeEvent, type ReactNode, type RefObject, useEffect, useRef, useState } from "react";
import { CloseIcon, UploadIcon } from "./WorkspaceIcons";

export type TerminalImageAction = {
  id: string;
  name: string;
  state: "queued" | "uploading" | "inserted" | "uploaded" | "error";
  message: string;
  retry?: unknown;
};

export function TerminalInputActions({
  ready,
  picker,
  images,
  onPick,
  onPicked,
  onInsert,
  onRetry,
  voice,
}: {
  ready: boolean;
  picker: RefObject<HTMLInputElement | null>;
  images: TerminalImageAction[];
  onPick: () => void;
  onPicked: (event: ChangeEvent<HTMLInputElement>) => void;
  onInsert: (id: string) => void;
  onRetry: (id: string) => void;
  /** Voice input; agent terminals only. */
  voice?: ReactNode;
}) {
  const [open, setOpen] = useState(false);
  const attachButton = useRef<HTMLButtonElement>(null);
  const previousImageCount = useRef(images.length);
  useEffect(() => {
    if (images.length > previousImageCount.current) setOpen(true);
    previousImageCount.current = images.length;
  }, [images.length]);
  const close = () => {
    setOpen(false);
    queueMicrotask(() => attachButton.current?.focus());
  };
  return (
    <section
      className="terminal-input-actions"
      aria-label="Terminal attachments"
      onKeyDown={(event) => {
        if (event.key === "Escape" && open) {
          event.preventDefault();
          close();
        }
      }}
    >
      <button
        ref={attachButton}
        type="button"
        className="terminal-header-action"
        disabled={!ready}
        aria-label="Attach image"
        title="Attach image"
        aria-expanded={open}
        onClick={() => setOpen((value) => !value)}
      >
        <UploadIcon /><span>Image</span>
        {images.length > 0 ? <b>{images.length}</b> : null}
      </button>
      {voice}
      <input
        ref={picker}
        type="file"
        accept="image/png,image/jpeg"
        multiple
        hidden
        onChange={onPicked}
      />
      {open ? <div className="attachment-popover">
        <div className="attachment-popover-heading"><strong>Images</strong><button type="button" className="attachment-popover-close" aria-label="Close attachments" onClick={close}><CloseIcon /></button></div>
        {images.length > 0 ? <div className="attachment-status" aria-live="polite">
          {images.map((result) => <div key={result.id}>
            <span title={result.name}>{result.name}</span>
            <small>{result.message}</small>
            {result.state === "uploaded" ? <button type="button" className="small" onClick={() => onInsert(result.id)}>Insert</button> : result.state === "error" && result.retry ? <button type="button" className="small" onClick={() => onRetry(result.id)}>Retry</button> : null}
          </div>)}
        </div> : <p className="attachment-empty">Choose a PNG or JPEG. On desktop you can also drop it directly onto the terminal.</p>}
        <button type="button" className="choose-image" disabled={!ready} onClick={onPick}>Choose image</button>
      </div> : null}
    </section>
  );
}
