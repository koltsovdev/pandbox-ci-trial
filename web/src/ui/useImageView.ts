import { useEffectEvent, useLayoutEffect, useRef, useState } from "react";

type Point = { clientX: number; clientY: number };
const distance = (a: Point, b: Point) => Math.hypot(a.clientX - b.clientX, a.clientY - b.clientY);
const middle = (a: Point, b: Point) => ({ clientX: (a.clientX + b.clientX) / 2, clientY: (a.clientY + b.clientY) / 2 });

const maxScale = 8;
const tallAspectRatio = 2.5;
const wheelSensitivity = .003;
const dragThresholdPx = 8;
const scrollTolerancePx = 1;
const swipeThresholdPx = 50;
const horizontalSwipeRatio = 1.5;
const doubleTapIntervalMs = 350;
const doubleTapRadiusPx = 28;
const doubleTapScale = 2;

export const isTallImage = (width: number, height: number) => height >= tallAspectRatio * width;

// Tall screenshots open at the top, as wide as the pane allows.
function fitScale(width: number, height: number, paneWidth: number, paneHeight: number) {
  return Math.min(1, paneWidth / width, isTallImage(width, height) ? 1 : paneHeight / height);
}

function zoomSize(width: number, value: number, fit: number) {
  const scale = Math.max(fit, Math.min(value, maxScale));
  return {
    scale, width: width * scale, percent: Math.max(1, Math.round(scale * 100)),
    canShrink: scale > fit, canGrow: scale < maxScale,
  };
}

// Account for the image moving as its margins shrink and the pinch center moving with the fingers.
function scrollDelta(before: DOMRect, after: DOMRect, ratio: number, from: Point, to = from) {
  return {
    left: after.left - before.left + (from.clientX - before.left) * (ratio - 1) + (from.clientX - to.clientX),
    top: after.top - before.top + (from.clientY - before.top) * (ratio - 1) + (from.clientY - to.clientY),
  };
}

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
export function useImageView(onStep: (direction: -1 | 1) => void, onClose: () => void, loading?: { width: number; height: number }) {
  // A cached image can be ready before the dialog portal mounts its content.
  const [element, setPane] = useState<HTMLDivElement | null>(null);
  const [zoom, setZoom] = useState<Zoom>();
  const step = useEffectEvent(onStep);
  const close = useEffectEvent(onClose);
  const loadingSize = useEffectEvent(() => loading);
  const refit = useRef<() => void>(undefined);
  const { width, height } = loading ?? {};

  // The original can replace its smaller copy in the middle of a touch, so the
  // gestures stay with the pane and only the size is taken again.
  useLayoutEffect(() => {
    const image = element?.querySelector("img");
    if (!element || !image) return;
    const watched = watchImage(element, image, setZoom, step, close, loadingSize);
    refit.current = watched.refit;
    return () => {
      refit.current = undefined;
      watched.dispose();
      setZoom(undefined);
    };
  }, [element]);
  useLayoutEffect(() => refit.current?.(), [element, width, height]);
  return { pane: setPane, zoom };
}

function watchImage(pane: HTMLDivElement, image: HTMLImageElement, update: (zoom: Zoom) => void, step: (direction: -1 | 1) => void,
  close: () => void, loadingSize: () => { width: number; height: number } | undefined) {
  const view = { scale: 0, fit: 0, zoomTo, reset, step, close };
  const resize = () => {
    // A smaller copy occupies the original's fitted rectangle without enabling zoom.
    const loading = loadingSize();
    if (loading) {
      image.style.width = `${loading.width * fitScale(loading.width, loading.height, pane.clientWidth, pane.clientHeight)}px`;
      return;
    }
    const { naturalWidth: width, naturalHeight: height } = image;
    if (!width || !height || !pane.clientWidth || !pane.clientHeight) return;
    const { scale, fit } = view;
    const top = scale ? pane.scrollTop / scale : 0;
    view.fit = fitScale(width, height, pane.clientWidth, pane.clientHeight);
    zoomTo(scale === fit ? view.fit : scale);
    if (scale) pane.scrollTop = top * view.scale;
  };

  function reset() {
    zoomTo(view.fit);
    pane.scrollTop = 0;
  }

  function zoomTo(value: number, from?: Point, to?: Point) {
    if (!view.fit) return;
    const before = image.getBoundingClientRect();
    const frame = pane.getBoundingClientRect();
    const anchor = from ?? { clientX: frame.left + pane.clientWidth / 2, clientY: frame.top + pane.clientHeight / 2 };
    const previous = view.scale;
    const { scale, width, ...controls } = zoomSize(image.naturalWidth, value, view.fit);
    view.scale = scale;
    pane.style.touchAction = controls.canShrink ? "pan-x pan-y" : "pan-y";
    image.style.width = `${width}px`;
    if (previous) {
      const delta = scrollDelta(before, image.getBoundingClientRect(), scale / previous, anchor, to);
      pane.scrollLeft += delta.left;
      pane.scrollTop += delta.top;
    }
    update({
      ...controls, dimensions: `${image.naturalWidth} × ${image.naturalHeight}`,
      change: factor => zoomTo(view.scale * factor), fit: reset,
    });
  }

  const { wheel, down, move, end, touchStart, touchMove, touchEnd } = imageGestures(pane, view);
  const observer = typeof ResizeObserver === "undefined" ? undefined : new ResizeObserver(resize);
  observer?.observe(pane);
  image.addEventListener("load", resize);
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
  return {
    refit() { if (image.complete || loadingSize()) resize(); },
    dispose() {
      observer?.disconnect();
      image.removeEventListener("load", resize);
      events.abort();
    },
  };
}

function imageGestures(pane: HTMLDivElement, view: {
  scale: number;
  fit: number;
  zoomTo: (value: number, from?: Point, to?: Point) => void;
  reset: () => void;
  step: (direction: -1 | 1) => void;
  close: () => void;
}) {
  const { zoomTo, reset, step, close } = view;
  const wheel = (event: WheelEvent) => {
    if (!event.ctrlKey) return;
    event.preventDefault();
    zoomTo(view.scale * Math.exp(-event.deltaY * wheelSensitivity), event);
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
    if (moved || distance(first, point) >= dragThresholdPx) {
      tap = undefined;
      const stayedOnRow = Math.abs(pane.scrollTop - startTop) < scrollTolerancePx;
      const horizontal = Math.abs(dx) > Math.max(swipeThresholdPx, Math.abs(dy) * horizontalSwipeRatio);
      if (view.scale === view.fit && stayedOnRow && horizontal) step(dx < 0 ? 1 : -1);
    } else if (first.target === pane) close();
    else if (tap && time - tap.at < doubleTapIntervalMs && distance(tap.point, point) < doubleTapRadiusPx) {
      tap = undefined;
      if (view.scale > view.fit) reset();
      else zoomTo(view.fit === 1 ? doubleTapScale : 1, point);
    } else tap = { point, at: time };
  };

  let mouse: PointerEvent | undefined;
  const down = (event: PointerEvent) => {
    if (event.pointerType === "touch" || event.button !== 0) return;
    if (!view.scale && event.target !== pane) return;
    pane.setPointerCapture(event.pointerId);
    begin(event);
    mouse = event;
  };
  const move = (event: PointerEvent) => {
    if (!mouse || mouse.pointerId !== event.pointerId) return;
    if (start && distance(start, event) >= dragThresholdPx) moved = true;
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
    if (start && distance(start, points[0]) >= dragThresholdPx) moved = true;
    if (!pinch || points.length !== 2) return;
    if (event.cancelable) event.preventDefault();
    const old = distance(pinch[0], pinch[1]);
    if (old) zoomTo(view.scale * distance(points[0], points[1]) / old, middle(pinch[0], pinch[1]), middle(points[0], points[1]));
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

  return { wheel, down, move, end, touchStart, touchMove, touchEnd };
}
