import type { OwnerView, Session } from "../../api";
import { hiddenAutomatic } from "../sessionList/sections";
import { isDeleting } from "../sandbox/useDeletionOutcomes";

// The server counts to 100, which means "more than 99".
const most = 100;

export const unreadText = (count: number) => count < most ? String(count) : "99+";

export function unreadLabel(count: number) {
  if (count >= most) return "More than 99 unread messages";
  return `${count} unread message${count === 1 ? "" : "s"}`;
}

export const sumUnread = (counts: number[]) => Math.min(most, counts.reduce((sum, count) => sum + count, 0));

/** The count a session shows. `watched` is the session whose newest message is on screen now. */
export function shownUnread(session: Session, { view, selected, watched }: {
  view: Pick<OwnerView, "hidden_feed_sources" | "show_automatic">; selected: string | null; watched?: string;
}) {
  if (!session.unread || session.id === watched || isDeleting(session) || view.hidden_feed_sources.includes("primary")) return 0;
  // An incompatible sandbox opens without its chat, so nothing could clear its count.
  if (session.incompatibility || hiddenAutomatic(session, view, selected)) return 0;
  return Math.min(most, session.unread);
}

const openListeners = new Map<string, () => void>();

/** A click in the list on the chat that is already open. */
export const openedAgain = {
  tell: (session: string) => openListeners.get(session)?.(),
  listen(session: string, listener: () => void) {
    openListeners.set(session, listener);
    return () => { if (openListeners.get(session) === listener) openListeners.delete(session); };
  },
};

let watchedSession: string | undefined;
const listeners = new Set<() => void>();

export const watched = {
  get: () => watchedSession,
  subscribe(listener: () => void) {
    listeners.add(listener);
    return () => { listeners.delete(listener); };
  },
  set(session: string, shown: boolean) {
    const next = shown ? session : watchedSession === session ? undefined : watchedSession;
    if (next === watchedSession) return;
    watchedSession = next;
    for (const listener of [...listeners]) listener();
  },
};
