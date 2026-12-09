import { useId, useLayoutEffect, useRef, useState, type ReactNode } from "react";
import { Button } from "./Button";
import "./ExpandableContent.css";

export function ExpandableContent({ children, expanded, onChange }: {
  children: ReactNode; expanded: boolean; onChange: (expanded: boolean) => void;
}) {
  const id = useId();
  const preview = useRef<HTMLDivElement>(null);
  const content = useRef<HTMLDivElement>(null);
  const [overflowing, setOverflowing] = useState(false);

  useLayoutEffect(() => {
    const container = preview.current;
    const body = content.current;
    if (!container || !body || expanded) return;
    const measure = () => setOverflowing(body.offsetHeight > container.clientHeight);
    measure();
    if (typeof ResizeObserver === "undefined") return;
    const observer = new ResizeObserver(measure);
    observer.observe(container);
    observer.observe(body);
    return () => observer.disconnect();
  }, [expanded]);

  return <div className="ui-expandable-content">
    <div id={id} ref={preview} className="ui-expandable-preview" data-expanded={expanded} data-overflowing={overflowing}
      onFocusCapture={event => {
        if (!expanded && event.target.getBoundingClientRect().bottom > event.currentTarget.getBoundingClientRect().bottom) {
          onChange(true);
        }
      }}>
      <div ref={content} className="ui-expandable-body">{children}</div>
    </div>
    {(overflowing || expanded) &&
      <Button appearance="editor" variant="link" aria-expanded={expanded} aria-controls={id}
        onClick={() => onChange(!expanded)}>{expanded ? "Collapse" : "Expand"}</Button>}
  </div>;
}
