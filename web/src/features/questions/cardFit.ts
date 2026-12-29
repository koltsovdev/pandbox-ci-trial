import { useLayoutEffect, useRef, useState, type RefObject } from "react";

// A card is as narrow as its text allows. The wide one takes what does not fit.
const narrowWidths = ["30rem", "37.5rem"];
export const wideWidth = "70rem";
const widthProperty = "--deck-width";
/** Cards fill a window of this size, so their width is not chosen. */
const smallWindow = "(max-width: 760px)";

export const isSmallWindow = () => window.matchMedia(smallWindow).matches;

const isCut = (card: Element) =>
  Array.from(card.querySelectorAll(".deck-clip")).some(text => text.scrollHeight > text.clientHeight + 1);
const fits = (part: Element | null) => !part || part.scrollHeight <= part.clientHeight + 1;

/** Changes the card at once: its transitions rest until the new layout is done. */
function still<Result>(card: HTMLElement, change: () => Result) {
  card.dataset.fitting = "";
  const result = change();
  void card.offsetWidth;
  delete card.dataset.fitting;
  return result;
}

function chooseWidth(card: HTMLElement, body: HTMLElement) {
  if (isSmallWindow()) return wideWidth;
  const current = card.style.getPropertyValue(widthProperty);
  return still(card, () => {
    const width = narrowWidths.find(width => {
      card.style.setProperty(widthProperty, width);
      return fits(body) && fits(card.querySelector("[data-sides]")) && !isCut(card);
    });
    card.style.setProperty(widthProperty, current);
    return width ?? wideWidth;
  });
}

/** Chooses the narrowest width at which the whole card is seen, and applies
 * the one the deck gives it: a card behind takes the width of the front one. */
export function useCardWidth(card: RefObject<HTMLElement | null>, body: RefObject<HTMLElement | null>, { width, wide, unfolded, content, room, onChoose }: {
  width?: string; wide?: boolean; unfolded: boolean;
  /** Changes with what the folded card shows. */
  content?: string;
  /** Changes with the space for the deck. */
  room: number;
  onChoose: (width: string) => void;
}) {
  useLayoutEffect(() => {
    // An unfolded card keeps the width it had.
    if (card.current && body.current && !unfolded) onChoose(wide ? wideWidth : chooseWidth(card.current, body.current));
  }, [card, body, wide, unfolded, content, room]);

  const placed = useRef(false);
  useLayoutEffect(() => {
    const element = card.current;
    if (!element || !width) return;
    const apply = () => element.style.setProperty(widthProperty, width);
    // The first width is where the card appears, not a movement.
    if (placed.current) apply();
    else still(element, apply);
    placed.current = true;
  }, [card, width]);
}

/** Follows the layout of the card. Returns whether a text is cut, so there is
 * something to unfold, and marks a body that goes on below its lower edge. */
export function useCut(card: RefObject<HTMLElement | null>, body: RefObject<HTMLElement | null>, unfolded: boolean, content?: string) {
  const [cut, setCut] = useState(false);
  useLayoutEffect(() => {
    const element = body.current;
    const whole = card.current;
    if (!element || !whole) return;
    const mark = () => element.toggleAttribute("data-continues", element.scrollTop < element.scrollHeight - element.clientHeight - 4);
    const measure = () => {
      if (!unfolded) setCut(isCut(whole));
      mark();
    };
    measure();
    element.addEventListener("scroll", mark, { passive: true });
    const observer = typeof ResizeObserver === "undefined" ? undefined : new ResizeObserver(measure);
    // The two answers of a yes/no question stand beside the body.
    for (const part of [...whole.children, ...element.children]) observer?.observe(part);
    return () => {
      element.removeEventListener("scroll", mark);
      observer?.disconnect();
    };
  }, [card, body, unfolded, content]);
  return cut;
}
