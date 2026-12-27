import type { ReactNode } from "react";
import { ExpandableContent } from "../../ui/ExpandableContent";

export type Expansion = {
  expandedSections: ReadonlySet<string>; setOpen: (key: string, open: boolean) => void;
  expandedCard?: string; setExpandedCard: (key?: string) => void;
};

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
