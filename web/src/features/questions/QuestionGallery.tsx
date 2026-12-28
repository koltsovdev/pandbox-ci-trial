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

function Picture({ image, large, tall, selected, onPress }: {
  image: ViewerImage; large: boolean; tall: boolean; selected: boolean; onPress: () => void;
}) {
  const button = useThumbnail(image.onVisible);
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
  const files: AttachmentFile[] = images.map(({ caption, type, size }, index) => ({
    key: String(index), name: `image-${index + 1}.${type.split("/")[1]}`, caption, size,
    fetch: signal => api.questionImage(id, number, index, signal),
  }));
  const [distant, setDistant] = useState(false);
  const { viewer, image } = useAttachmentViewer(files, missing, distant);
  const [index, select] = useState(0);
  const gallery = useRef<HTMLDivElement>(null);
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
  const picture = (i: number, large: boolean) => {
    const item = image(i);
    const { width, height } = images[i];
    function press() {
      if (item.onRetry) {
        if (large) gallery.current?.focus({ preventScroll: true });
        item.onRetry();
      } else if (!large && gallery.current && getComputedStyle(gallery.current).getPropertyValue(thumbnailActionProperty).trim() === selectThumbnailAction) {
        select(i);
      } else item.onOpen();
    }
    return <Picture key={files[i].key} image={item} large={large} onPress={press}
      tall={!large && isTallImage(width, height)} selected={!large && !answered && i === index} />;
  };

  return <div ref={gallery} className="question-gallery" tabIndex={-1} data-own-gestures data-question-gallery data-gallery-open={open || undefined}>
    {!answered && <div className="question-picture">
      {picture(index, true)}
      {image(index).src && <IconMaximize aria-hidden="true" size={18} />}
      <div className="question-caption">
        <span dir="auto">{files[index].caption}</span>
        {files.length > 1 && <span>{index + 1} / {files.length}</span>}
      </div>
    </div>}
    <div className="question-thumbnails">{files.map((_, i) => picture(i, false))}</div>
    {viewer}
  </div>;
}
