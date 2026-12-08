import { getDefaultZIndex, Modal, type ModalProps } from "@mantine/core";
import { useId, useLayoutEffect, useRef, useState, useSyncExternalStore } from "react";
import "./Dialog.css";

type DialogProps = Omit<ModalProps, "opened" | "onClose" | "closeOnEscape" | "overlayProps" | "zIndex"> & {
  opened?: boolean;
  appearance?: "legacy";
  onCancel?: () => void;
  busy?: boolean;
  cancelOnEscape?: boolean;
  overlayProps?: Omit<NonNullable<ModalProps["overlayProps"]>, "onClick" | "onPointerDown">;
  zIndex?: number;
};

const priorities = new Map<string, number>();
const listeners = new Set<() => void>();
let layers: ReadonlyMap<string, number> = new Map();
let top: string | undefined;
let lastFocused: HTMLElement | null = null;

function updateLayers() {
  // Preserve the configured z-index for a single layer and break ties by open order.
  const ordered = [...priorities].sort(([, left], [, right]) => left - right);
  let previous = -Infinity;
  layers = new Map(ordered.map(([id, priority]) => {
    previous = Math.max(priority, previous + 1);
    return [id, previous];
  }));
  top = ordered.at(-1)?.[0];
  listeners.forEach(listener => listener());
}

function rememberFocus(event: FocusEvent) {
  if (event.target instanceof HTMLElement && event.target !== document.body) lastFocused = event.target;
}

function subscribe(listener: () => void) {
  if (!listeners.size) document.addEventListener("focusin", rememberFocus);
  listeners.add(listener);
  return () => {
    listeners.delete(listener);
    if (!listeners.size) {
      document.removeEventListener("focusin", rememberFocus);
      lastFocused = null;
    }
  };
}

const snapshot = () => layers;
// Mantine's default entrance slides the dialog 30px down while it fades in.
// A press on a control during those 200ms can be released over a neighbour,
// so the click lands on their common ancestor and the action is lost. The
// dialog fades in place instead, over the same duration.
const entrance = { transition: "fade", duration: 200 } satisfies ModalProps["transitionProps"];
const legacyProps = {
  centered: true,
  size: "34rem",
  xOffset: "1rem",
  yOffset: "1rem",
  withinPortal: false,
  lockScroll: false,
  transitionProps: { duration: 0 },
  classNames: { root: "ui-legacy-dialog-root", inner: "ui-legacy-dialog-frame", content: "ui-legacy-dialog" },
} satisfies Partial<ModalProps>;

function activeElement() {
  if (typeof document === "undefined") return null;
  const focused = document.activeElement;
  // An async opener can be disabled before its dialog opens.
  return focused instanceof HTMLElement && focused !== document.body ? focused : lastFocused;
}

function available(element: HTMLElement | null): element is HTMLElement {
  return Boolean(element?.isConnected && !element.closest("[inert], [hidden]")
    && element.getClientRects().length && getComputedStyle(element).visibility !== "hidden");
}

export function Dialog({
  opened = true, appearance, busy = false, onCancel, cancelOnEscape = false, zIndex,
  withCloseButton = true, trapFocus = true, returnFocus = true, closeOnClickOutside = true,
  onExitTransitionEnd, overlayProps, attributes, closeButtonProps, ...props
}: DialogProps) {
  const id = useId();
  const modal = useRef<HTMLDivElement>(null);
  const activeLayers = useSyncExternalStore(subscribe, snapshot, snapshot);
  const topmost = top === undefined || top === id;
  const legacy = appearance === "legacy";
  const priority = zIndex ?? (legacy ? 20 : getDefaultZIndex("modal"));
  const [focus, setFocus] = useState(() => ({ opened, opener: opened ? activeElement() : null }));
  // Read the opener before the parent becomes inert in the same commit.
  if (opened !== focus.opened) setFocus({ opened, opener: opened ? activeElement() : focus.opener });

  const restoreFocus = () => {
    if (!returnFocus) return;
    const target = available(focus.opener) ? focus.opener : legacy ? document.querySelector<HTMLElement>(".workspace-menu-button") : null;
    if (available(target) && (!top || target.closest<HTMLElement>("[data-dialog-layer]")?.dataset.dialogLayer === top)) {
      target.focus({ preventScroll: true });
    }
  };

  useLayoutEffect(() => {
    if (!opened) return;
    return () => {
      // A conditionally rendered dialog may unmount without an exit transition.
      queueMicrotask(() => { if (!modal.current) restoreFocus(); });
    };
  }, [opened, focus.opener, returnFocus, legacy]);

  useLayoutEffect(() => {
    if (!opened) return;
    priorities.set(id, priority);
    updateLayers();
    return () => {
      priorities.delete(id);
      updateLayers();
    };
  }, [id, opened, priority]);

  useLayoutEffect(() => {
    if (opened && topmost && busy) {
      // The focused button or field may have become disabled during submit.
      modal.current?.querySelector<HTMLElement>('[role="dialog"]')?.focus({ preventScroll: true });
    }
  }, [opened, topmost, busy]);

  return <Modal {...(legacy ? legacyProps : undefined)} {...props} ref={modal} opened={opened} zIndex={activeLayers.get(id) ?? priority}
    transitionProps={{ ...(legacy ? legacyProps.transitionProps : entrance), ...props.transitionProps }}
    data-dialog-layer={id} returnFocus={false}
    onExitTransitionEnd={() => {
      restoreFocus();
      onExitTransitionEnd?.();
    }}
    trapFocus={trapFocus && topmost}
    onClose={() => {
      if (opened && !busy && top === id) onCancel?.();
    }}
    closeOnClickOutside={closeOnClickOutside && Boolean(onCancel)} closeOnEscape={Boolean(onCancel) && cancelOnEscape && topmost && !busy}
    withCloseButton={Boolean(onCancel) && withCloseButton && (!busy || legacy)}
    closeButtonProps={legacy ? { ...closeButtonProps, className: "icon-button", "aria-label": "Close", icon: "×", disabled: busy } : closeButtonProps}
    overlayProps={{ ...(legacy && { gradient: "var(--color-scrim)" }), ...overlayProps, onPointerDown: event => event.preventDefault() }}
    attributes={{
      ...attributes,
      ...(legacy && { title: { component: "h1", ...attributes?.title } }),
      content: {
        ...attributes?.content,
        inert: attributes?.content?.inert || !opened || !topmost || undefined,
        "data-pending": busy || undefined,
      },
    }} />;
}
