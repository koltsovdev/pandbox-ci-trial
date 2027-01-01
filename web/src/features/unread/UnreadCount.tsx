import "./unread.css";
import { useSyncExternalStore } from "react";
import type { Session } from "../../api";
import { useOwnerView } from "../account/OwnerViewProvider";
import { shownUnread, unreadText, watched } from "./unread";

/** The count is part of the accessible name of the button around it. */
export function UnreadCount({ count }: { count: number }) {
  return count > 0 ? <b className="unread-count" aria-hidden="true">{unreadText(count)}</b> : null;
}

export function useShownUnread(selected: string | null) {
  const { view, extended } = useOwnerView();
  const open = useSyncExternalStore(watched.subscribe, watched.get);
  const shown = extended ? view : { ...view, show_automatic: true };
  return (session: Session) => shownUnread(session, { view: shown, selected, watched: open });
}

/** Tells that a session other than the open one has unread messages. */
export function useUnreadElsewhere(sessions: Session[], selected: string | null) {
  const count = useShownUnread(selected);
  return sessions.some(session => session.id !== selected && count(session) > 0);
}
