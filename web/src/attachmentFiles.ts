export const MAX_UPLOAD_BYTES = 10 * 1024 * 1024;

export function attachmentPath(name: string) {
  return `/workspace/attachments/${name}`;
}

export function filesFromTransfer(transfer: DataTransfer): { files: File[]; urlOnly: boolean } {
  const fromItems = Array.from(transfer.items ?? [])
    .filter(item => item.kind === "file")
    .map(item => item.getAsFile())
    .filter((file): file is File => Boolean(file));
  const files = fromItems.length ? fromItems : Array.from(transfer.files ?? []);
  const urlOnly = files.length === 0 && Array.from(transfer.types ?? []).some(type => type === "text/uri-list" || type === "text/html");
  return { files, urlOnly };
}

export function isFileTransfer(transfer: DataTransfer | null): boolean {
  return Boolean(transfer && Array.from(transfer.types ?? []).includes("Files"));
}

export function guardFileNavigation() {
  const blockFileNavigation = (event: DragEvent) => {
    if (isFileTransfer(event.dataTransfer)) event.preventDefault();
  };
  window.addEventListener("dragover", blockFileNavigation, true);
  window.addEventListener("drop", blockFileNavigation, true);
  return () => {
    window.removeEventListener("dragover", blockFileNavigation, true);
    window.removeEventListener("drop", blockFileNavigation, true);
  };
}
