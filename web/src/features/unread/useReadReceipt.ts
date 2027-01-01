import { useLayoutEffect, useRef, type RefObject } from "react";
import { api, APIError } from "../../api";
import { watched } from "./unread";

const checkMs = 250;
const steadyMs = 500;
// Scroll offsets and heights round to whole pixels, so at the very end the
// last row can stay this much lower. Its own bottom padding is larger.
const roundingPixels = 2;
// Pending sends can leave only the padding of the last saved row in view.
const visiblePixels = 40;
const confirmed = new Map<string, number>();

type Feed = {
  /** The published position these rows were loaded to, when nothing newer is known. */
  through?: number;
  /** The last saved row, or -1. */
  lastIndex: number;
  /** The height of the composer over the end of the feed. */
  inset: number;
};

const windowActive = () => document.visibilityState === "visible" && document.hasFocus();

// The bottom edge of the last row is above the composer, and nothing covers
// it: a dialog, an opened file or the session list.
function endOnScreen(viewport: HTMLElement | null, { lastIndex, inset }: Feed) {
  const row = viewport?.querySelector(`li[data-index="${lastIndex}"]`);
  if (!viewport || !row || viewport.closest("[inert]")) return false;
  const area = viewport.getBoundingClientRect();
  const { top, bottom } = row.getBoundingClientRect();
  if (bottom <= top || bottom - area.top < Math.min(bottom - top, visiblePixels) || bottom > area.bottom - inset + roundingPixels) return false;
  const y = Math.max(area.top + 1, bottom - 2);
  return [.25, .5, .75].every(part => viewport.contains(document.elementFromPoint(area.left + area.width * part, y)));
}

/** Confirms what the owner has seen, on every device at once: only the
 * position that was on screen, and only while its end stays there. */
export function useReadReceipt({ conversationID, sandbox, viewport, unread, ...feed }: Feed & {
  conversationID: string; sandbox: string; viewport: RefObject<HTMLElement | null>;
  /** Nothing is checked or sent without unread messages. */
  unread: boolean;
}) {
  const rendered = useRef<Feed>(feed);
  useLayoutEffect(() => { rendered.current = feed; });
  const sending = useRef(false);
  // Counts the times the end left the screen or was not known.
  const showing = useRef(0);
  // The same position is not sent again in the showing its request failed in,
  // and after a refusal nothing is until the chat opens again.
  const failed = useRef<{ through: number; showing: number }>(undefined);
  const refused = useRef(false);

  useLayoutEffect(() => {
    if (!unread) return;
    let timer: number | undefined;
    let candidate: { through: number; since: number } | undefined;

    async function send(through: number) {
      const attempt = { through, showing: showing.current };
      sending.current = true;
      try {
        await api.markConversationRead(conversationID, through);
        confirmed.set(conversationID, Math.max(confirmed.get(conversationID) ?? 0, through));
      } catch (reason) {
        if (reason instanceof APIError && [400, 404].includes(reason.status)) refused.current = true;
        else failed.current = attempt;
      } finally {
        sending.current = false;
      }
    }

    const check = () => {
      const active = windowActive();
      if (active) timer ??= window.setInterval(check, checkMs);
      else {
        window.clearInterval(timer);
        timer = undefined;
      }
      const shown = active && endOnScreen(viewport.current, rendered.current);
      const { through } = rendered.current;
      // The end of rows that newer ones may follow is not the end of the chat.
      watched.set(sandbox, shown && Boolean(through));
      if (!shown || !through) {
        candidate = undefined;
        showing.current++;
        return;
      }
      const blocked = failed.current?.showing === showing.current ? failed.current.through : 0;
      if (sending.current || refused.current || through <= Math.max(blocked, confirmed.get(conversationID) ?? 0)) {
        candidate = undefined;
      } else if (!candidate) {
        candidate = { through, since: performance.now() };
      } else if (performance.now() - candidate.since >= steadyMs) {
        // Newer rows may have arrived meanwhile: they get their own half second.
        void send(candidate.through);
        candidate = undefined;
      }
    };

    check();
    window.addEventListener("focus", check);
    window.addEventListener("blur", check);
    document.addEventListener("visibilitychange", check);
    return () => {
      window.clearInterval(timer);
      window.removeEventListener("focus", check);
      window.removeEventListener("blur", check);
      document.removeEventListener("visibilitychange", check);
      watched.set(sandbox, false);
      showing.current++;
    };
  }, [conversationID, sandbox, viewport, unread]);
}
