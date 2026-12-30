import { useEffect, useState } from "react";
import { CloseIcon, PaperclipIcon } from "../../WorkspaceIcons";
import { Button } from "../../ui/Button";
import { binarySize } from "../../ui/formatNumber";
import type { DraftAttachment } from "./outbox";

export type ComposerAttachmentControls = {
  selected: readonly DraftAttachment[];
  add: (files: readonly File[]) => void;
  remove: (id: string) => void;
  file: (id: string) => File | undefined;
};

function Thumbnail({ file }: { file: File | undefined }) {
  const [src, setSrc] = useState<string>();
  useEffect(() => {
    if (!file) return;
    // The web app's image policy admits data URLs for local previews.
    const reader = new FileReader();
    reader.onload = () => setSrc(typeof reader.result === "string" ? reader.result : undefined);
    reader.readAsDataURL(file);
    return () => {
      reader.onload = null;
      reader.abort();
    };
  }, [file]);

  return src ? <img src={src} alt="" onError={() => setSrc(undefined)} /> : <PaperclipIcon className="icon" aria-hidden="true" />;
}

export function ComposerAttachments({ selected, file, remove }: ComposerAttachmentControls) {
  if (!selected.length) return null;
  return <ul className="composer-attachments" aria-label="Attachments">
    {selected.map(attachment => <li key={attachment.id}>
      <span className="composer-attachment-preview"><Thumbnail file={attachment.image ? file(attachment.id) : undefined} /></span>
      <span className="composer-attachment-description">
        <span dir="auto" title={attachment.name}>{attachment.name}</span>
        <small>{binarySize(attachment.size)}</small>
      </span>
      <Button appearance="icon" variant="secondary" touchTarget aria-label={`Remove ${attachment.name}`}
        onClick={() => remove(attachment.id)}><CloseIcon /></Button>
    </li>)}
  </ul>;
}
