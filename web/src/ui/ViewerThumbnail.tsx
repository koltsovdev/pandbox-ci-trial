import { useEffect, useRef } from "react";
import { AttachmentThumbnail } from "./AttachmentThumbnail";
import { attachmentKind, type AttachmentFile, type Preview } from "./attachmentTypes";

const thumbnailDwellMs = 150;

export function useThumbnail(onVisible?: () => void) {
  const card = useRef<HTMLButtonElement>(null);
  const visible = useRef(onVisible);
  visible.current = onVisible;
  const wantsThumbnail = Boolean(onVisible);

  useEffect(() => {
    const element = card.current;
    if (!wantsThumbnail || !element) return;
    if (typeof IntersectionObserver === "undefined") return visible.current?.();
    // A card the reader scrolls past, or one the feed shows for a frame while
    // it settles at the latest message, does not load its file.
    let dwell: number | undefined;
    const observer = new IntersectionObserver(entries => {
      window.clearTimeout(dwell);
      if (!entries.at(-1)?.isIntersecting) return;
      dwell = window.setTimeout(() => {
        observer.disconnect();
        visible.current?.();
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

export function ViewerThumbnail({ file, preview, onVisible, onOpen, current }: {
  file: AttachmentFile; preview?: Preview; onVisible?: () => void; onOpen: () => void; current: boolean;
}) {
  const button = useThumbnail(onVisible);
  useEffect(() => {
    if (current) button.current?.scrollIntoView?.({ block: "nearest", inline: "nearest" });
  }, [current]);
  return <button ref={button} type="button" data-kind={attachmentKind(file.name)} aria-label={`Show ${file.caption || file.name}`} aria-current={current || undefined} onClick={onOpen}>
    <AttachmentThumbnail file={file} preview={preview} />
  </button>;
}
