import { IconFile, IconFileText, IconFileTypePdf, IconFileZip, IconPhoto } from "@tabler/icons-react";
import { attachmentKind, attachmentTypeLabel, type AttachmentFile, type Preview } from "./attachmentTypes";
import { binarySize } from "./formatNumber";

function TypeIcon({ name }: { name: string }) {
  const kind = attachmentKind(name);
  const label = attachmentTypeLabel(name);
  const Icon = kind === "image" ? IconPhoto : kind === "text" ? IconFileText : label === "PDF" ? IconFileTypePdf
    : ["ZIP", "GZ", "TGZ", "TAR", "7Z", "RAR", "XZ", "BZ2"].includes(label) ? IconFileZip : IconFile;
  return <Icon className="ui-attachment-icon" aria-hidden="true" stroke={1.6} />;
}

export function AttachmentThumbnail({ file, preview, size = "card", onImageError }: {
  file: AttachmentFile; preview?: Preview; size?: "card" | "large"; onImageError?: () => void;
}) {
  return <span className="ui-attachment-thumbnail" data-size={size}>
    {preview?.state === "image" ? <img src={preview.url} alt="" draggable={false} onError={onImageError} /> : <TypeIcon name={file.name} />}
  </span>;
}

// History records no size for a user's attachments; once the browser has
// the bytes, their length is the size.
export function attachmentSize(file: AttachmentFile, preview?: Preview) {
  return file.size ?? (preview && "blob" in preview ? preview.blob.size : preview?.state === "large" ? preview.size : undefined);
}

export function attachmentDescription(file: AttachmentFile, preview?: Preview) {
  const size = attachmentSize(file, preview);
  return [attachmentTypeLabel(file.name), size === undefined ? undefined : binarySize(size)].filter(Boolean).join(" · ");
}
