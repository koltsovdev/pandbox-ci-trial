import { useEffect, type RefObject } from "react";

const TABBABLE =
  'button:not([disabled]), input:not([disabled]), select:not([disabled]), textarea:not([disabled]), [href], [tabindex]:not([tabindex="-1"])';

function visible(element: Element) {
  return !element.closest("[inert], [hidden]") && element.getClientRects().length > 0;
}

function tabbables(container: Element) {
  return Array.from(container.querySelectorAll<HTMLElement>(TABBABLE)).filter(visible);
}

/** The modal dialog that owns focus now: nested confirmations open last. */
function topDialog() {
  const dialogs = Array.from(document.querySelectorAll('[role="dialog"][aria-modal="true"]')).filter(visible);
  return dialogs[dialogs.length - 1] ?? null;
}

/**
 * Adds the dock's controls to the Tab cycle of the open modal dialog, so a
 * keyboard reaches Stop and Cancel without closing it. Only the crossings
 * between the dialog and the dock are handled; everything else stays with
 * the dialog's own focus trap.
 */
export function useDockInDialogTabCycle(dock: RefObject<HTMLElement | null>, enabled: boolean) {
  useEffect(() => {
    if (!enabled) return;
    const onKeyDown = (event: KeyboardEvent) => {
      const panel = dock.current;
      const dialog = topDialog();
      if (event.key !== "Tab" || !panel || !dialog) return;
      const inDialog = tabbables(dialog);
      const inDock = tabbables(panel);
      const active = document.activeElement;
      const edge = event.shiftKey
        ? new Map([[inDialog[0], inDock[inDock.length - 1]], [inDock[0], inDialog[inDialog.length - 1]]])
        : new Map([[inDialog[inDialog.length - 1], inDock[0]], [inDock[inDock.length - 1], inDialog[0]]]);
      const next = active instanceof HTMLElement ? edge.get(active) : undefined;
      if (!next) return;
      // Runs before the dialog's trap, which would otherwise wrap inside the dialog.
      event.preventDefault();
      event.stopImmediatePropagation();
      next.focus();
    };
    window.addEventListener("keydown", onKeyDown, true);
    return () => window.removeEventListener("keydown", onKeyDown, true);
  }, [dock, enabled]);
}
