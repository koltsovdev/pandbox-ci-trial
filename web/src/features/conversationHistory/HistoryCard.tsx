import type { ReactNode } from "react";
import { Disclosure, DisclosureIndicator } from "../../ui/Disclosure";
import { ExpandableContent } from "../../ui/ExpandableContent";

export type Expansion = {
  expandedSections: ReadonlySet<string>; setOpen: (key: string, open: boolean) => void;
  expandedCard?: string; setExpandedCard: (key?: string) => void;
};

export function Details({ id, title, children, expansion }: { id: string; title: string; children: ReactNode; expansion: Expansion }) {
  const open = expansion.expandedSections.has(id);
  return <Disclosure className="history-details" open={open}
    onToggle={event => expansion.setOpen(id, event.currentTarget.open)}
    summary={<summary><DisclosureIndicator>{title}</DisclosureIndicator></summary>}>
    {open && children}
  </Disclosure>;
}

export function CardContent({ id, expansion, children }: { id: string; expansion: Expansion; children: ReactNode }) {
  return <ExpandableContent expanded={expansion.expandedCard === id}
    onChange={open => expansion.setExpandedCard(open ? id : undefined)}>{children}</ExpandableContent>;
}

export function Card({ title, status, tone, preview, children }: {
  title: ReactNode; status?: ReactNode; tone?: "warning" | "danger"; children?: ReactNode;
  preview?: { id: string; expansion: Expansion };
}) {
  const body = <div className="history-card-body">
    <div className="history-card-header"><strong>{title}</strong>{status && <span className="history-card-status">{status}</span>}</div>
    {children}
  </div>;
  return <div className={preview ? "history-card history-tool-card" : "history-card"} data-tone={tone}>
    {preview ? <CardContent {...preview}>{body}</CardContent> : body}
  </div>;
}
