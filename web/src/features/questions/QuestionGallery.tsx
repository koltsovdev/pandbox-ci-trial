import { IconMaximize } from "@tabler/icons-react";
import { useEffect, useLayoutEffect, useRef, useState } from "react";
import { api, APIError, type ClosedQuestion, type Question } from "../../api";
import { useAttachmentViewer, type ViewerImage } from "../../ui/Attachments";
import type { AttachmentFile } from "../../ui/attachmentTypes";
import { Button } from "../../ui/Button";
import { isTallImage } from "../../ui/useImageView";
import { useThumbnail } from "../../ui/ViewerThumbnail";
import "./gallery.css";

export const thumbnailActionProperty = "--thumbnail-action";
export const selectThumbnailAction = "select";

const answeredImageMargin = "1000px 0px";
const missing = (error: unknown) => error instanceof APIError && error.status === 404;

function Picture({ image, large, tall, selected, load, onPress }: {
  image: ViewerImage; large: boolean; tall: boolean; selected: boolean; load: boolean; onPress: () => void;
}) {
  const button = useThumbnail(load ? image.onVisible : undefined);
  const { caption, missing, onRetry } = image;
  if (large && onRetry) return <div className="question-image-error">
    <span role="alert">Couldn’t load this image</span>
    <Button variant="secondary" onClick={onPress}>Retry</Button>
  </div>;
  return <button className="question-image" type="button" ref={button} aria-current={selected || undefined} disabled={missing}
    title={caption} aria-label={onRetry ? `Retry ${caption}` : missing ? image.placeholder : large ? `Open ${caption}` : caption}
    onClick={event => {
      // Also remember the opener on browsers that don't focus tapped buttons.
      event.currentTarget.focus({ preventScroll: true });
      onPress();
    }}>
    {image.src ? <img data-tall={tall || undefined} src={image.src} alt="" draggable={false} onError={image.onImageError} />
      : image.placeholder}
  </button>;
}

export function QuestionGallery({ question, answered }: {
  question: Question | ClosedQuestion; answered?: boolean;
}) {
  const { conversation_id: id, number, images = [] } = question;
  function file(index: number, preview?: "card" | "thumb"): AttachmentFile {
    const { caption, type, size } = images[index];
    return {
      key: `${preview ?? "original"}/${index}`, name: `image-${index + 1}.${type.split("/")[1]}`, caption, size,
      fetch: signal => api.questionImage(id, number, index, signal, preview),
    };
  }
  const files = images.map((_, i) => file(i));
  const [distant, setDistant] = useState(false);
  const { viewer, image } = useAttachmentViewer(files, missing, distant, { file, images });
  const [index, select] = useState(0);
  const gallery = useRef<HTMLDivElement>(null);
  const [wide, setWide] = useState<boolean>();
  useLayoutEffect(() => {
    const row = gallery.current;
    if (answered || !row) return;
    const measure = () => setWide(getComputedStyle(row).getPropertyValue(thumbnailActionProperty).trim() === selectThumbnailAction);
    if (typeof ResizeObserver === "undefined") return measure();
    const observer = new ResizeObserver(measure);
    observer.observe(row);
    return () => observer.disconnect();
  }, [answered]);

  // Keep nearby rows warm. The fixed-size buttons stay mounted when their images are released.
  useEffect(() => {
    const row = gallery.current;
    if (!answered || !row || typeof IntersectionObserver === "undefined") return;
    const observer = new IntersectionObserver(entries => setDistant(!entries.at(-1)?.isIntersecting),
      { root: row.closest(".questions-page"), rootMargin: answeredImageMargin });
    observer.observe(row);
    return () => observer.disconnect();
  }, [answered]);

  const open = Boolean(viewer);
  useLayoutEffect(() => {
    if (!open) return;
    // After a resize the opener may be hidden, leaving Dialog no focus target.
    return () => queueMicrotask(() => {
      if (document.activeElement === document.body) gallery.current?.focus({ preventScroll: true });
    });
  }, [open]);
  const selected = image(index, true);
  // Give the main picture (or first phone thumbnail) the whole link before loading the strip.
  const first = answered || wide === undefined ? undefined : wide ? selected : image(0, false);
  useEffect(() => { first?.onVisible?.(); }, [first?.onVisible]);
  const loadStrip = answered || first?.loading === false;
  const picture = (i: number, large: boolean) => {
    const item = large ? selected : image(i, false);
    const { width, height } = images[i];
    function press() {
      if (item.onRetry) {
        if (large) gallery.current?.focus({ preventScroll: true });
        item.onRetry();
      } else if (!large && wide) {
        select(i);
      } else item.onOpen();
    }
    return <Picture key={files[i].key} image={item} large={large} load={!large && loadStrip} onPress={press}
      tall={!large && isTallImage(width, height)} selected={!large && !answered && i === index} />;
  };

  return <div ref={gallery} className="question-gallery" tabIndex={-1} data-own-gestures data-question-gallery data-gallery-open={open || undefined}>
    {!answered && <div className="question-picture">
      {picture(index, true)}
      {selected.src && <IconMaximize aria-hidden="true" size={18} />}
      <div className="question-caption">
        <span dir="auto">{files[index].caption}</span>
        {files.length > 1 && <span>{index + 1} / {files.length}</span>}
      </div>
    </div>}
    <div className="question-thumbnails">{files.map((_, i) => picture(i, false))}</div>
    {viewer}
  </div>;
}
