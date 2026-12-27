import { useEffectEvent, useLayoutEffect, useState } from "react";

type Point = { clientX: number; clientY: number };
const distance = (a: Point, b: Point) => Math.hypot(a.clientX - b.clientX, a.clientY - b.clientY);
const middle = (a: Point, b: Point) => ({ clientX: (a.clientX + b.clientX) / 2, clientY: (a.clientY + b.clientY) / 2 });
const maxScale = 8;

type Zoom = {
  dimensions: string;
  percent: number;
  canShrink: boolean;
  canGrow: boolean;
  change: (factor: number) => void;
  fit: () => void;
};

/** Keep the point under the pointer still when zooming. The scroll pane
 * handles the edges, centering (auto margins) and ordinary wheel scrolling. */
export function useImageView(onStep: (direction: -1 | 1) => void, onClose: () => void) {
  // A cached image can be ready before the dialog portal mounts its content.
  const [element, setPane] = useState<HTMLDivElement | null>(null);
  const [zoom, setZoom] = useState<Zoom>();
  const step = useEffectEvent(onStep);
  const close = useEffectEvent(onClose);

  useLayoutEffect(() => {
    const image = element?.querySelector("img");
    if (!element || !image) return;
    const dispose = watchImage(element, image, setZoom, step, close);
    return () => {
      dispose();
      setZoom(undefined);
    };
  }, [element]);
  return { pane: setPane, zoom };
}

function watchImage(pane: HTMLDivElement, image: HTMLImageElement, update: (zoom: Zoom) => void, step: (direction: -1 | 1) => void, close: () => void) {
  let scale = 0, fit = 0;
  const resize = () => {
    const { naturalWidth: width, naturalHeight: height } = image;
    if (!width || !height || !pane.clientWidth || !pane.clientHeight) return;
    // Tall screenshots open at the top, as wide as the pane allows.
    const atFit = scale === fit;
    fit = Math.min(1, pane.clientWidth / width, height >= 2.5 * width ? 1 : pane.clientHeight / height);
    const top = scale ? pane.scrollTop / scale : 0;
    zoomTo(atFit ? fit : scale);
    pane.scrollTop = top * scale;
  };

  function reset() {
    zoomTo(fit);
    pane.scrollTop = 0;
  }

  function zoomTo(value: number, from?: Point, to = from) {
    if (!fit) return;
    const before = image.getBoundingClientRect();
    const frame = pane.getBoundingClientRect();
    const x = (from?.clientX ?? frame.left + pane.clientWidth / 2) - before.left;
    const y = (from?.clientY ?? frame.top + pane.clientHeight / 2) - before.top;
    const previous = scale;
    scale = Math.max(fit, Math.min(value, maxScale));
    pane.style.touchAction = scale > fit ? "pan-x pan-y" : "pan-y";
    image.style.width = `${image.naturalWidth * scale}px`;
    if (previous) {
      const after = image.getBoundingClientRect();
      const ratio = scale / previous;
      pane.scrollLeft += after.left - before.left + x * (ratio - 1) + (from && to ? from.clientX - to.clientX : 0);
      pane.scrollTop += after.top - before.top + y * (ratio - 1) + (from && to ? from.clientY - to.clientY : 0);
    }
    update({
      dimensions: `${image.naturalWidth} × ${image.naturalHeight}`,
      percent: Math.max(1, Math.round(scale * 100)), canShrink: scale > fit, canGrow: scale < maxScale,
      change: factor => zoomTo(scale * factor), fit: reset,
    });
  }

  const wheel = (event: WheelEvent) => {
    if (!event.ctrlKey) return;
    event.preventDefault();
    zoomTo(scale * Math.exp(-event.deltaY * .003), event);
  };

  let start: PointerEvent | Touch | undefined;
  let startTop = 0;
  let moved = false;
  let tap: { point: Point; at: number } | undefined;
  const begin = (point: PointerEvent | Touch) => {
    start = point;
    startTop = pane.scrollTop;
    moved = false;
  };
  const finish = (point: Point, time: number) => {
    const first = start;
    start = undefined;
    if (!first) return;
    const dx = point.clientX - first.clientX;
    const dy = point.clientY - first.clientY;
    if (moved || distance(first, point) >= 8) {
      tap = undefined;
      const stayedOnRow = Math.abs(pane.scrollTop - startTop) < 1;
      if (scale === fit && stayedOnRow && Math.abs(dx) > Math.max(50, Math.abs(dy) * 1.5)) step(dx < 0 ? 1 : -1);
    } else if (first.target === pane) close();
    else if (tap && time - tap.at < 350 && distance(tap.point, point) < 28) {
      tap = undefined;
      if (scale > fit) reset();
      else zoomTo(fit === 1 ? 2 : 1, point);
    } else tap = { point, at: time };
  };

  let mouse: PointerEvent | undefined;
  const down = (event: PointerEvent) => {
    if (!scale || event.pointerType === "touch" || event.button !== 0) return;
    pane.setPointerCapture(event.pointerId);
    begin(event);
    mouse = event;
  };
  const move = (event: PointerEvent) => {
    if (!mouse || mouse.pointerId !== event.pointerId) return;
    if (start && distance(start, event) >= 8) moved = true;
    pane.scrollLeft += mouse.clientX - event.clientX;
    pane.scrollTop += mouse.clientY - event.clientY;
    mouse = event;
  };
  const end = (event: PointerEvent) => {
    if (!mouse || mouse.pointerId !== event.pointerId) return;
    mouse = undefined;
    if (event.type === "pointerup") finish(event, event.timeStamp);
    else start = undefined;
  };

  // Native one-finger scrolling keeps its inertia. Touch events continue
  // after the browser has cancelled pointer events for a scroll.
  let pinch: TouchList | undefined;
  const touchStart = (event: TouchEvent) => {
    if (event.touches.length === 1) begin(event.touches[0]);
    else {
      start = tap = undefined;
      pinch = event.touches;
    }
  };
  const touchMove = (event: TouchEvent) => {
    const points = event.touches;
    if (start && distance(start, points[0]) >= 8) moved = true;
    if (!pinch || points.length !== 2) return;
    if (event.cancelable) event.preventDefault();
    const old = distance(pinch[0], pinch[1]);
    if (old) zoomTo(scale * distance(points[0], points[1]) / old, middle(pinch[0], pinch[1]), middle(points[0], points[1]));
    pinch = points;
  };
  const touchEnd = (event: TouchEvent) => {
    pinch = undefined;
    if (event.type === "touchcancel") start = tap = undefined;
    else if (!event.touches.length) {
      // Closing on touchend would send the following click to the page underneath.
      if (start?.target === pane && event.cancelable) event.preventDefault();
      finish(event.changedTouches[0], event.timeStamp);
    }
  };

  const observer = typeof ResizeObserver === "undefined" ? undefined : new ResizeObserver(resize);
  observer?.observe(pane);
  image.addEventListener("load", resize);
  if (image.complete) resize();
  const events = new AbortController();
  const { signal } = events;
  pane.addEventListener("wheel", wheel, { signal, passive: false });
  pane.addEventListener("pointerdown", down, { signal });
  pane.addEventListener("pointermove", move, { signal });
  pane.addEventListener("pointerup", end, { signal });
  pane.addEventListener("pointercancel", end, { signal });
  pane.addEventListener("touchstart", touchStart, { signal, passive: true });
  pane.addEventListener("touchmove", touchMove, { signal, passive: false });
  pane.addEventListener("touchend", touchEnd, { signal });
  pane.addEventListener("touchcancel", touchEnd, { signal });
  return () => {
    observer?.disconnect();
    image.removeEventListener("load", resize);
    events.abort();
  };
}
