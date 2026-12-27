import { useEffect, useRef, type RefObject } from "react";

export type Direction = -1 | 1;

type Deck = {
  /** The front card and the part of it that scrolls. */
  card: () => HTMLElement | null;
  body: () => HTMLElement | null;
  /** While the user types or dictates, the card does not move. */
  locked: () => boolean;
  /** An unfolded card only scrolls. */
  unfolded: boolean;
  canPage: (direction: Direction) => boolean;
  page: (direction: Direction) => void;
  /** Set on a card that is answered with a swipe to the left (-1) or right (1). */
  swipe?: (side: Direction) => void;
};

type Drag = { card: HTMLElement; x: number; y: number; at: number; target: Element; axis?: "x" | "y" | "scroll";
  /** What this gesture scrolls when the browser does not: a part of the card beside its body, or the mouse. */
  scrolls?: { pane: HTMLElement; from: number };
};

// How far a card is dragged before it moves on, in pixels; a quick flick needs less.
const answerDistance = 130;
const answerFlick = { distance: 60, speed: .7 };
const pageDistance = 90;
const pageFlick = { distance: 35, speed: .5 };
// Wheel events closer than this are one movement, with its inertia.
const wheelPause = 200;
const wheelTravel = 30;
// Inertia lasts longer than a second and only fades. After this time a clear
// rise of the speed, in pixels per millisecond, is the next flick. The size of
// one event tells nothing: a busy page gets several of them joined.
const nextFlick = { after: 450, rise: 1.5, step: .25, measure: 50, compared: 4 };

/** Fields keep their own gestures. */
const ownGestures = "[data-own-gestures]";

function canScroll(body: HTMLElement | null, direction: Direction) {
  if (!body) return false;
  return direction > 0 ? body.scrollTop + body.clientHeight < body.scrollHeight - 1 : body.scrollTop > 1;
}

/** A wide table on the card scrolls sideways itself. */
function scrollsSideways(target: Element, card: HTMLElement | null) {
  for (let node: Element | null = target; node && node !== card; node = node.parentElement) {
    if (node.scrollWidth > node.clientWidth + 1 && /auto|scroll/.test(getComputedStyle(node).overflowX)) return true;
  }
  return false;
}

/** The part of the card that a movement over `target` scrolls: the one under
 * it while it can go on, otherwise the body. */
function scrollPane(target: Element, body: HTMLElement | null, direction: Direction) {
  const beside = target.closest<HTMLElement>("[data-sides]");
  return beside && canScroll(beside, direction) ? beside : body;
}

const passed = (distance: number, elapsed: number, far: number, flick: { distance: number; speed: number }) =>
  Math.abs(distance) > far || Math.abs(distance) > flick.distance && Math.abs(distance) / Math.max(1, elapsed) > flick.speed;

/** Moves the deck with a finger, the mouse and the wheel. Every gesture
 * scrolls a long card first: only a new one that starts at its edge pages. */
export function useDeckGestures(stage: RefObject<HTMLElement | null>, deck: Deck) {
  const latest = useRef(deck);
  latest.current = deck;

  useEffect(() => {
    const element = stage.current;
    if (!element) return;
    let drag: Drag | undefined;

    const begin = (target: EventTarget | null, x: number, y: number, at: number) => {
      drag = undefined;
      const { locked } = latest.current;
      const card = latest.current.card();
      if (!(target instanceof Element) || target.closest(ownGestures) || !card?.contains(target) || locked()) return;
      drag = { card, x, y, at, target };
    };
    const settle = () => {
      const card = drag?.card;
      drag = undefined;
      if (!card) return;
      delete card.dataset.dragging;
      card.style.removeProperty("transform");
      card.style.removeProperty("--swipe");
    };
    /** The gesture under way. It ends without an effect when another card has
     * come to the front: the user meant the one it started on. */
    const ongoing = () => {
      if (drag && latest.current.card() !== drag.card) settle();
      return drag;
    };
    /** Moves the card; false leaves the movement to the browser. */
    const move = (x: number, y: number, mouse = false) => {
      const drag = ongoing();
      if (!drag) return false;
      const { card } = drag;
      const { body, unfolded, canPage, swipe } = latest.current;
      const dx = x - drag.x, dy = y - drag.y;
      if (!drag.axis) {
        if (Math.hypot(dx, dy) < 6) return false;
        drag.axis = Math.abs(dx) > Math.abs(dy) ? "x" : "y";
        if (drag.axis === "x") {
          if (scrollsSideways(drag.target, card)) drag.axis = "scroll";
        } else {
          const direction = dy < 0 ? 1 : -1;
          const pane = scrollPane(drag.target, body(), direction);
          if (unfolded || canScroll(pane, direction)) {
            drag.axis = "scroll";
            if (pane && (mouse || !pane.contains(drag.target))) drag.scrolls = { pane, from: pane.scrollTop };
          }
        }
      }
      if (drag.axis === "scroll") {
        if (!drag.scrolls) return false;
        drag.scrolls.pane.scrollTop = drag.scrolls.from - dy;
        return true;
      }
      card.dataset.dragging = "";
      if (drag.axis === "x") {
        const shift = swipe ? dx : dx * .12;
        card.style.transform = `translateX(${shift}px) rotate(${shift * .045}deg)`;
        if (swipe) card.style.setProperty("--swipe", String(Math.max(-1, Math.min(1, dx / 110))));
      } else {
        card.style.transform = `translateY(${dy * (canPage(dy < 0 ? 1 : -1) ? .8 : .15)}px)`;
      }
      return true;
    };
    const end = (x: number, y: number, at: number) => {
      const drag = ongoing();
      if (!drag) return;
      const { axis } = drag;
      const dx = x - drag.x, dy = y - drag.y, elapsed = at - drag.at;
      settle();
      const { swipe, canPage, page } = latest.current;
      if (axis === "x" && swipe && passed(dx, elapsed, answerDistance, answerFlick)) swipe(dx > 0 ? 1 : -1);
      const direction = dy < 0 ? 1 : -1;
      if (axis === "y" && canPage(direction) && passed(dy, elapsed, pageDistance, pageFlick)) page(direction);
    };

    // Touch events and not pointer events: a prevented touchmove is the only
    // way to take a vertical movement from the browser once its direction is
    // known, and a long card keeps its native scrolling.
    const onTouchStart = (event: TouchEvent) => {
      if (event.touches.length > 1) return settle();
      const touch = event.touches[0];
      begin(event.target, touch.clientX, touch.clientY, event.timeStamp);
    };
    const onTouchMove = (event: TouchEvent) => {
      const touch = event.touches[0];
      if (move(touch.clientX, touch.clientY) && event.cancelable) event.preventDefault();
    };
    const onTouchEnd = (event: TouchEvent) => {
      const touch = event.changedTouches[0];
      end(touch.clientX, touch.clientY, event.timeStamp);
    };

    const onMouseMove = (event: MouseEvent) => { move(event.clientX, event.clientY, true); };
    const releaseMouse = () => {
      window.removeEventListener("mousemove", onMouseMove);
      window.removeEventListener("mouseup", onMouseUp);
    };
    const onMouseUp = (event: MouseEvent) => {
      releaseMouse();
      // The click that follows a drag must not press the option under it.
      if (drag?.axis) {
        const ignore = (click: Event) => { click.preventDefault(); click.stopPropagation(); };
        window.addEventListener("click", ignore, { capture: true, once: true });
        window.setTimeout(() => window.removeEventListener("click", ignore, true), 0);
      }
      end(event.clientX, event.clientY, event.timeStamp);
    };
    const onMouseDown = (event: MouseEvent) => {
      const body = latest.current.body();
      const onScrollbar = event.target === body && body && event.clientX > body.getBoundingClientRect().left + body.clientWidth;
      if (event.button !== 0 || onScrollbar) return;
      begin(event.target, event.clientX, event.clientY, event.timeStamp);
      if (!drag) return;
      window.addEventListener("mousemove", onMouseMove);
      window.addEventListener("mouseup", onMouseUp);
    };
    // A link on the card would start the browser's own drag.
    const onDragStart = (event: DragEvent) => event.preventDefault();

    let wheelAt = -Infinity, pagedAt = -Infinity, travel = 0, spent = false;
    let speeds: number[] = [], measuredAt = 0, measured = 0;
    /** Adds an event to the measured speed. Returns whether it rose. */
    const rises = (size: number, now: number) => {
      measured += size;
      if (now - measuredAt < nextFlick.measure) return false;
      const speed = measured / (now - measuredAt);
      const peak = Math.max(...speeds);
      speeds = [...speeds, speed].slice(-nextFlick.compared);
      measuredAt = now;
      measured = 0;
      return speed > peak * nextFlick.rise && speed - peak > nextFlick.step;
    };
    const onWheel = (event: WheelEvent) => {
      if (event.ctrlKey || !(event.target instanceof Element) || event.target.closest(ownGestures) ||
        Math.abs(event.deltaX) > Math.abs(event.deltaY)) return;
      const now = event.timeStamp;
      const direction = event.deltaY > 0 ? 1 : -1;
      const distance = event.deltaMode === WheelEvent.DOM_DELTA_LINE ? event.deltaY * 16 : event.deltaY;
      const paused = now - wheelAt > wheelPause;
      const rose = !paused && rises(Math.abs(distance), now);
      if (paused || rose && travel !== 0 && spent && now - pagedAt >= nextFlick.after) {
        travel = 0;
        spent = false;
        speeds = [];
        measuredAt = now;
        measured = 0;
      }
      wheelAt = now;
      const { body, locked, unfolded, canPage, page } = latest.current;
      // Beside the body the browser has nothing to scroll.
      const target = event.target;
      const pane = scrollPane(target, body(), direction);
      const scroll = () => {
        if (!pane || pane.contains(target)) return;
        event.preventDefault();
        pane.scrollTop += distance;
      };
      if (unfolded || locked()) return scroll();
      if (!travel && !spent && canScroll(pane, direction)) spent = true;
      // The rest of a movement that scrolled the card only scrolls.
      if (spent && !travel) return scroll();
      // The inertia of a movement that paged must not scroll the next card.
      event.preventDefault();
      travel += distance;
      if (spent || Math.abs(travel) < wheelTravel) return;
      spent = true;
      pagedAt = now;
      if (canPage(direction)) page(direction);
    };

    element.addEventListener("touchstart", onTouchStart, { passive: true });
    element.addEventListener("touchmove", onTouchMove, { passive: false });
    element.addEventListener("touchend", onTouchEnd);
    element.addEventListener("touchcancel", settle);
    element.addEventListener("mousedown", onMouseDown);
    element.addEventListener("dragstart", onDragStart);
    element.addEventListener("wheel", onWheel, { passive: false });
    return () => {
      element.removeEventListener("touchstart", onTouchStart);
      element.removeEventListener("touchmove", onTouchMove);
      element.removeEventListener("touchend", onTouchEnd);
      element.removeEventListener("touchcancel", settle);
      element.removeEventListener("mousedown", onMouseDown);
      element.removeEventListener("dragstart", onDragStart);
      element.removeEventListener("wheel", onWheel);
      releaseMouse();
    };
  }, [stage]);
}
