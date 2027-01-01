import { useLayoutEffect, useRef, useState, type SyntheticEvent } from "react";
import "./Attachments.css";

const startDeadlineMs = 10_000;

/**
 * An HTML file as a live page. public/page-viewer.html closes the network for
 * it, and neither frame has the app's origin. The page can say only three words,
 * over a port of its own: the app never listens to messages of its window.
 */
export function AttachmentPage({ name, html, onClose, onSilent }: {
  name: string; html: string; onClose: () => void; onSilent: () => void;
}) {
  const [blocked, setBlocked] = useState(false);
  const port = useRef<MessagePort>(undefined);
  const deadline = useRef<number>(undefined);
  const handlers = useRef({ onClose, onSilent });
  handlers.current = { onClose, onSilent };

  // Set before the frame can load, so that "ready" always finds it.
  useLayoutEffect(() => {
    deadline.current = window.setTimeout(() => handlers.current.onSilent(), startDeadlineMs);
    return () => {
      window.clearTimeout(deadline.current);
      port.current?.close();
    };
  }, []);

  function send({ currentTarget: frame }: SyntheticEvent<HTMLIFrameElement>) {
    if (port.current || !frame.contentWindow) return;
    const { port1, port2 } = new MessageChannel();
    port.current = port1;
    port1.onmessage = ({ data }) => {
      if (data === "ready") window.clearTimeout(deadline.current);
      else if (data === "blocked") setBlocked(true);
      else if (data === "escape") handlers.current.onClose();
    };
    // A sandboxed frame has no origin to name here.
    frame.contentWindow.postMessage({ html, title: name }, "*", [port2]);
  }

  return <div className="ui-attachment-viewer-page">
    {/* The dialog's focus trap passes over a frame without a tabindex. */}
    <iframe src="/page-viewer.html" sandbox="allow-scripts" referrerPolicy="no-referrer" title={name} tabIndex={0} onLoad={send} />
    {blocked && <p className="ui-attachment-viewer-note" role="status">
      Internet is off for this page, so parts of it may be missing. Download has the full file.
    </p>}
  </div>;
}
