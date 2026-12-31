import { useLayoutEffect, useState, type ReactNode } from "react";
import type { Session } from "../../api";
import { Button } from "../../ui/Button";

const recentMs = 3000;

export type DeletionOutcome = {
  /** Deleted on another device while its page was open here. Set for a few seconds. */
  deleted?: { name?: string };
  /** Its deletion was accepted here and then failed. */
  undeleted?: Session;
};

const sandboxLabel = (name?: string) => name ? `Sandbox ${name}` : "Sandbox";

/** The one line under the card: what just happened first, then a deletion that failed, then the keys. */
export function DeckNotice({ pending, answered, deletion, dictating, onOpen, children }: {
  pending: boolean; /** The key of the card that was answered elsewhere. */ answered?: string;
  deletion?: DeletionOutcome; dictating: boolean; onOpen: (session: Session) => void; children: ReactNode;
}) {
  const { deleted, undeleted } = deletion ?? {};
  const [recent, setRecent] = useState(false);
  const covered = Boolean(deleted);
  useLayoutEffect(() => {
    if (!answered || covered) return;
    setRecent(true);
    const timer = window.setTimeout(() => setRecent(false), recentMs);
    return () => window.clearTimeout(timer);
  }, [answered, covered]);

  if (deleted) return <p role="status">{sandboxLabel(deleted.name)} was deleted</p>;
  if (pending) return <p role="status">Answer pending on another device</p>;
  if (answered && (recent || !undeleted)) return <p role="status">Answered on another device</p>;
  if (undeleted) return <p className="deck-unsent" role="alert">
    <span>{sandboxLabel(undeleted.display_identity?.name)} wasn’t deleted</span>
    <Button variant="link" disabled={dictating} onClick={() => onOpen(undeleted)}>Show</Button>
  </p>;
  return children;
}
