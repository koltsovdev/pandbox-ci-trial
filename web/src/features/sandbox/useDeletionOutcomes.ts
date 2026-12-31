import { useEffect, useRef, useState } from "react";
import type { Session } from "../../api";
import { isUnfinishedCreation } from "../../sessionProjection";

export const deletedNoticeMs = 3000;

export function isDeleting(session: Session) {
  return Boolean(session.deletion_phase) || ["checking_close", "deleting"].includes(session.status);
}

/** The server removes a sandbox that was never created by itself: nobody asked for it. */
export function isAutomaticCleanup(session: Session) {
  return !session.deletion_requested_at && (session.status === "failed" || isDeleting(session) || isUnfinishedCreation(session));
}

/** A deletion that this page started and the server accepted. `told`: the user has seen that it failed. */
type Deletion = { id: string; operation?: string; seen: boolean; blocked: boolean; state: "running" | "failed" | "told" };

function advance(deletion: Deletion, session: Session, open: boolean): Deletion | undefined {
  const deleting = isDeleting(session);
  const refused = !deleting && (deletion.seen || Boolean(deletion.operation) && session.operation_id === deletion.operation);
  const blocked = Boolean(session.deletion_error);
  const failed = deletion.state !== "running" || refused || blocked && !deletion.blocked;
  const state = !failed ? "running" : open || deletion.state === "told" ? "told" : "failed";
  if (state === "told" && !deleting) return undefined;
  const next = {
    ...deletion, state, seen: deletion.seen || deleting,
    // Force delete starts from a blocked deletion: its old error is not a new failure.
    blocked: deletion.blocked && blocked,
  } satisfies Deletion;
  return next.state === deletion.state && next.seen === deletion.seen && next.blocked === deletion.blocked ? deletion : next;
}

function settle(deletions: Deletion[], sessions: readonly Session[], openID?: string) {
  const next = deletions.flatMap(deletion => {
    const session = sessions.find(item => item.id === deletion.id);
    return session ? advance(deletion, session, session.id === openID) ?? [] : deletion;
  });
  return next.length === deletions.length && next.every((item, index) => item === deletions[index]) ? deletions : next;
}

/** What the Questions page says about deletions after the user has left the deleted sandbox. */
export function useDeletionOutcomes(sessions: readonly Session[], openID?: string) {
  const [deletions, setDeletions] = useState<Deletion[]>([]);
  const [deleted, setDeleted] = useState<{ name?: string }>();
  /** Requests without an answer yet, and whether the deletion was already blocked when each was sent. */
  const requests = useRef(new Map<string, boolean>());
  useEffect(() => setDeletions(current => settle(current, sessions, openID)), [deletions, sessions, openID]);
  useEffect(() => {
    if (!deleted) return;
    const timer = window.setTimeout(() => setDeleted(undefined), deletedNoticeMs);
    return () => window.clearTimeout(timer);
  }, [deleted]);

  const isBlocked = (id: string) => Boolean(sessions.find(session => session.id === id)?.deletion_error);
  const accept = (id: string, operation?: string) => {
    // The workspace can show a new error before the answer arrives.
    const blocked = requests.current.get(id) ?? isBlocked(id);
    setDeletions(current => [...current.filter(item => item.id !== id), { id, operation, blocked, seen: false, state: "running" }]);
  };
  /** The workspace can drop the sandbox before the answer to our request arrives. */
  const request = async (id: string, send: () => Promise<void>) => {
    requests.current.set(id, isBlocked(id));
    try { await send(); }
    finally { requests.current.delete(id); }
  };
  return {
    accept, request,
    startedHere: (id: string) => requests.current.has(id) || deletions.some(item => item.id === id),
    deleted, announce: (session: Session) => setDeleted({ name: session.display_identity?.name }),
    undeleted: sessions.find(session => deletions.some(item => item.id === session.id && item.state === "failed")),
  };
}
