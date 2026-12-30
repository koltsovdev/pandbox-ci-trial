import { useId, useState, type ReactNode } from "react";
import { Button } from "../../ui/Button";

export const previewEntries = 10;

/** What deleting a sandbox loses: a count of all entries, the first 10, all on request. */
export function DeletionEntries({ count, entries }: { count: string; entries: { key: string; content: ReactNode }[] }) {
  const id = useId();
  const [expanded, setExpanded] = useState(false);
  if (!entries.length) return null;
  const more = entries.length > previewEntries;
  const shown = expanded || !more ? entries : entries.slice(0, previewEntries);
  return <div className="deletion-entries">
    <div className="deletion-entries-head">
      <p id={`${id}-count`}>{count}</p>
      {more && <Button variant="link" aria-expanded={expanded} aria-controls={`${id}-list`} onClick={() => setExpanded(!expanded)}>
        {expanded ? `Show first ${previewEntries}` : `Show all ${entries.length}`}
      </Button>}
    </div>
    {/* Only this list scrolls, vertically, also from the keyboard; a long path wraps and stays whole. */}
    <ul id={`${id}-list`} className="change-list" tabIndex={0} aria-labelledby={`${id}-count`}>
      {shown.map(entry => <li key={entry.key}>{entry.content}</li>)}
    </ul>
  </div>;
}
