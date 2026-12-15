import { useRef, useState, type ReactNode } from "react";
import { Button } from "./Button";
import { Dialog } from "./Dialog";
import { DialogActions } from "./DialogActions";
import "./IconUpload.css";

type Props = {
  name: string;
  url?: string;
  fallback?: ReactNode;
  paperBackground?: boolean;
  opened: boolean;
  onCancel: () => void;
  custom: boolean;
  available: boolean;
  loadError: string;
  publicImage: boolean;
  onReload: () => void;
  onUpload: (file: File) => Promise<void>;
  onReset: () => Promise<void>;
};

export function IconUpload({ name, url, fallback, paperBackground, opened, onCancel, custom, available, loadError, publicImage, onReload, onUpload, onReset }: Props) {
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const active = useRef(false);
  const chooser = useRef<HTMLInputElement>(null);
  const uploadButton = useRef<HTMLButtonElement>(null);
  const locked = busy || !available;

  async function change(mutation: () => Promise<void>) {
    if (active.current || !available) return;
    active.current = true;
    setBusy(true);
    setError("");
    try {
      await mutation();
    } catch (reason) {
      setError(reason instanceof Error ? reason.message : "Could not save the icon.");
    } finally {
      active.current = false;
      setBusy(false);
      uploadButton.current?.focus();
    }
  }

  function cancel() {
    setError("");
    onCancel();
  }

  return (
    <Dialog opened={opened} onCancel={cancel} busy={busy}
      title={`Custom icon for ${name}`} centered size="27rem" cancelOnEscape withCloseButton
      closeButtonProps={{ "aria-label": "Close" }} zIndex={180}>
      <div className="icon-upload-controls" aria-busy={busy}>
        {url ? <img src={url} width={64} height={64} alt={`${name} icon preview`} data-paper={paperBackground || undefined} /> : fallback}
        <p>Choose a PNG, WebP or JPEG image up to 1 MiB and 1024 pixels per side.</p>
        {publicImage && <p>This image is available at a public URL so Mattermost can display it on agent posts.</p>}
        <input ref={chooser} type="file" hidden accept="image/png,image/webp,image/jpeg" aria-label={`Choose an icon for ${name}`}
          onChange={event => {
            const file = event.currentTarget.files?.[0];
            event.currentTarget.value = "";
            if (file) void change(() => onUpload(file));
          }} />
        {loadError && <p role="alert">{loadError}</p>}
        {error && <p role="alert">{error}</p>}
        {busy && <p role="status">Saving icon…</p>}
        <DialogActions>
          {loadError
            ? <Button type="button" onClick={onReload}>Retry</Button>
            : <Button ref={uploadButton} type="button" data-autofocus aria-disabled={locked}
                onClick={() => { if (!locked && !active.current) chooser.current?.click(); }}>
                {custom ? "Replace icon" : "Upload icon"}
              </Button>}
          {custom && <Button type="button" variant="secondary" aria-disabled={locked}
            onClick={() => void change(onReset)}>Reset to default</Button>}
        </DialogActions>
      </div>
    </Dialog>
  );
}
