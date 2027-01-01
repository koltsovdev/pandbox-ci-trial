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
  /** The first unread message. Servers that do not name it mark the whole chat read at its end. */
  firstUnread?: number;
  /** The chat is still looking for the place it opens at. */
  paused?: boolean;
  /** The owner has seen the messages through this one. */
  onRead?: (through: number) => void;
};

const windowActive = () => document.visibilityState === "visible" && document.hasFocus();

// The bottom edge of the element is above the composer, and nothing covers
// it: a dialog, an opened file or the session list. The feed's own button may.
function endOnScreen(viewport: HTMLElement, element: Element, inset: number) {
  const area = viewport.getBoundingClientRect();
  const { top, bottom } = element.getBoundingClientRect();
  if (bottom <= top || bottom - area.top < Math.min(bottom - top, visiblePixels) || bottom > area.bottom - inset + roundingPixels) return false;
  const y = Math.max(area.top + 1, bottom - 2);
  const feed = viewport.parentElement ?? viewport;
  return [.25, .5, .75].every(part => feed.contains(document.elementFromPoint(area.left + area.width * part, y)));
}

// What the owner sees: the end of the chat, and the last message whose end is on screen.
function onScreen(viewport: HTMLElement | null, { lastIndex, inset, paused }: Feed) {
  if (!viewport || paused || viewport.closest("[inert]")) return { end: false };
  const row = viewport.querySelector(`li[data-index="${lastIndex}"]`);
  const message = Array.from(viewport.querySelectorAll<HTMLElement>("[data-message-seq]")).reverse()
    .find(element => endOnScreen(viewport, element, inset));
  return { end: Boolean(row && endOnScreen(viewport, row, inset)), message: Number(message?.dataset.messageSeq) || undefined };
}

/** Confirms what the owner has seen, on every device at once: only a message
 * whose end was on screen, and only once the feed has stood still with it. */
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
    let offset: number | undefined;

    async function send(through: number) {
      const attempt = { through, showing: showing.current };
      sending.current = true;
      rendered.current.onRead?.(through);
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
      const { end, message } = active ? onScreen(viewport.current, rendered.current) : { end: false };
      const { through: published, firstUnread } = rendered.current;
      // The end of rows that newer ones may follow is not the end of the chat.
      const whole = end && Boolean(published);
      watched.set(sandbox, whole);
      const through = firstUnread === undefined ? whole ? published : undefined
        : message && message >= firstUnread ? message : undefined;
      const moved = offset !== viewport.current?.scrollTop;
      offset = viewport.current?.scrollTop;
      // At the end the feed itself moves, to follow what the agent writes.
      if (moved && !end || through && candidate && through < candidate.through) candidate = undefined;
      if (!through) {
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
