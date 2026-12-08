import type { Terminal } from "@xterm/xterm";
import "./terminalTextSelection.css";

/**
 * The canvas is still the terminal renderer. This text surface lets the browser
 * own selection and its clipboard menu, including iOS selection handles.
 * Only a selection snapshot is painted; live output stays in xterm.
 */
export function attachTerminalTextSelection(terminal: Terminal, host: HTMLElement) {
  const screen = terminal.element?.querySelector<HTMLElement>(".xterm-screen");
  if (!screen) return { dispose() {} };
  const surface = document.createElement("div");
  surface.className = "terminal-text-surface";
  // Editable semantics expose Paste in Safari/iOS's native menu. beforeinput
  // prevents history edits; all actual input still passes through xterm.
  surface.contentEditable = "true";
  surface.spellcheck = false;
  surface.setAttribute("autocapitalize", "off");
  surface.setAttribute("autocorrect", "off");
  surface.setAttribute("aria-label", "Terminal text");
  surface.setAttribute("role", "textbox");
  surface.setAttribute("aria-multiline", "true");
  surface.title = "Select text to copy. Hold Option/Alt to use application mouse controls or open links.";
  const text = document.createElement("div");
  const measure = document.createElement("canvas").getContext("2d");
  surface.append(text);
  host.append(surface);

  let timer = 0;
  let disposed = false;
  let pointerDown = false;
  let dragFrame = 0;
  let dragX = 0;
  let dragY = 0;
  let dragAnchor: Range | null = null;
  let touchY: number | null = null;
  let touchRemainder = 0;
  let lineHeight = 1;
  let scrollFromTerminal = 0;
  const apple = /Mac|iPhone|iPad|iPod/.test(navigator.platform);
  const copyModifier = (event: KeyboardEvent) => event.metaKey || (!apple && event.ctrlKey);
  const caretAt = (x: number, y: number) => document.caretRangeFromPoint?.(x, y) ?? null;
  const selected = () => {
    const selection = document.getSelection();
    return Boolean(selection && !selection.isCollapsed &&
      surface.contains(selection.anchorNode) && surface.contains(selection.focusNode));
  };
  const frozen = () => pointerDown || selected();
  const syncScroll = () => {
    if (frozen()) return;
    scrollFromTerminal = terminal.buffer.active.viewportY * lineHeight;
    surface.scrollTop = scrollFromTerminal;
  };
  const render = () => {
    window.clearTimeout(timer);
    timer = 0;
    if (disposed || frozen()) return;
    const box = screen.getBoundingClientRect();
    const hostBox = host.getBoundingClientRect();
    if (!box.width || !box.height) return;
    lineHeight = box.height / terminal.rows;
    if (measure) measure.font = `${terminal.options.fontSize}px ${terminal.options.fontFamily}`;
    Object.assign(surface.style, {
      left: `${box.left - hostBox.left}px`, top: `${box.top - hostBox.top}px`,
      width: `${box.width}px`, height: `${box.height}px`,
      fontFamily: terminal.options.fontFamily,
      fontSize: `${terminal.options.fontSize}px`, lineHeight: `${lineHeight}px`,
      // xterm rounds cell widths to physical pixels. Match that width in CSS.
      letterSpacing: `${measure ? box.width / terminal.cols - measure.measureText("M").width : 0}px`,
    });
    surface.style.setProperty("--terminal-line-height", `${lineHeight}px`);
    const buffer = terminal.buffer.active;
    for (let row = 0; row < buffer.length; row++) {
      const line = buffer.getLine(row)!;
      const nextWrapped = buffer.getLine(row + 1)?.isWrapped;
      // Trim unused cells (including the padding before a wrapped wide glyph),
      // while preserving spaces actually printed by the application.
      const value = line.translateToString(true);
      let element = text.children[row] as HTMLElement | undefined;
      if (!element) {
        element = document.createElement("span");
        text.append(element);
      }
      // Soft wraps must not become line breaks when copied. The fixed-height
      // spans wrap visually; only hard line endings are real text newlines.
      const content = value + (nextWrapped ? "" : "\n");
      if (element.textContent !== content) element.textContent = content;
    }
    while (text.children.length > buffer.length) text.lastChild?.remove();
    surface.classList.remove("has-selection");
    syncScroll();
  };
  const schedule = () => {
    if (!timer && !disposed) timer = window.setTimeout(render, 50);
  };
  const selectionChanged = () => {
    surface.classList.toggle("has-selection", selected());
    if (!frozen()) schedule();
  };
  const start = (event: PointerEvent) => {
    if (event.button !== 0) return;
    // Flush pending output before the browser chooses its selection anchor.
    if (!frozen()) render();
    pointerDown = true;
    dragAnchor = event.pointerType === "mouse"
      ? caretAt(event.clientX, event.clientY) : null;
  };
  const end = () => {
    if (!pointerDown) return;
    pointerDown = false;
    dragAnchor = null;
    window.cancelAnimationFrame(dragFrame);
    dragFrame = 0;
    selectionChanged();
  };
  const scrollDrag = () => {
    dragFrame = 0;
    if (!pointerDown) return;
    const box = surface.getBoundingClientRect();
    const x = Math.max(box.left + 1, Math.min(dragX, box.right - 1));
    const y = Math.max(box.top + 1, Math.min(dragY, box.bottom - 1));
    // Preserve the original anchor if Chromium collapses a vertical drag in
    // a nested editable/scrollable surface. The resulting Range stays native.
    if (dragAnchor && !selected()) {
      const caret = caretAt(x, y);
      if (caret && surface.contains(caret.startContainer) && surface.contains(dragAnchor.startContainer))
        document.getSelection()?.setBaseAndExtent(dragAnchor.startContainer, dragAnchor.startOffset, caret.startContainer, caret.startOffset);
    }
    if (!selected()) return;
    const distance = dragY < box.top ? dragY - box.top : dragY > box.bottom ? dragY - box.bottom : 0;
    if (!distance) return;
    const previous = surface.scrollTop;
    surface.scrollTop += Math.sign(distance) * Math.min(Math.abs(distance), lineHeight * 4);
    if (surface.scrollTop !== previous) {
      // Chromium does not consistently autoscroll nested editable surfaces.
      // Keep its native Range, extending the focus at the newly visible edge.
      const caret = caretAt(
        x,
        distance < 0 ? box.top + 1 : box.bottom - 1,
      );
      if (caret && surface.contains(caret.startContainer))
        document.getSelection()?.extend(caret.startContainer, caret.startOffset);
      dragFrame = window.requestAnimationFrame(scrollDrag);
    }
  };
  const drag = (event: PointerEvent) => {
    if (!pointerDown || event.pointerType !== "mouse") return;
    dragX = event.clientX;
    dragY = event.clientY;
    if (!dragFrame) dragFrame = window.requestAnimationFrame(scrollDrag);
  };
  const click = (event: MouseEvent) => {
    if (event.detail === 1 && !selected()) terminal.focus();
  };
  const touchStart = (event: TouchEvent) => {
    touchY = event.touches.length === 1 ? event.touches[0].clientY : null;
    touchRemainder = 0;
  };
  const touchMove = (event: TouchEvent) => {
    // Native selection handles and pinch zoom belong to the browser. Ordinary
    // vertical swipes retain xterm's scrolling, including after pinch zoom.
    if (selected() || touchY === null || event.touches.length !== 1) return;
    const next = event.touches[0].clientY;
    touchRemainder += next - touchY;
    touchY = next;
    if (Math.abs(touchRemainder) < 8) return;
    pointerDown = false;
    const lines = Math.trunc(touchRemainder / lineHeight);
    if (lines) {
      terminal.scrollLines(-lines);
      touchRemainder -= lines * lineHeight;
    }
    event.preventDefault();
  };
  const scroll = () => {
    if (Math.abs(surface.scrollTop - scrollFromTerminal) < 1) return;
    if (!selected()) terminal.scrollToLine(Math.round(surface.scrollTop / lineHeight));
  };
  const copy = (event: ClipboardEvent) => {
    if (!selected() || !event.clipboardData) return;
    event.clipboardData.setData("text/plain", document.getSelection()!.getRangeAt(0).cloneContents().textContent ?? "");
    event.preventDefault();
  };
  const paste = (event: ClipboardEvent) => {
    if (!event.clipboardData) return;
    event.preventDefault();
    event.stopPropagation();
    terminal.paste(event.clipboardData.getData("text/plain"));
    document.getSelection()?.removeAllRanges();
    terminal.focus();
    schedule();
  };
  const keydown = (event: KeyboardEvent) => {
    const key = event.key.toLowerCase();
    if (copyModifier(event) && !event.altKey && key === "c" && selected()) return;
    if (copyModifier(event) && !event.altKey && key === "v") return;
    if (event.shiftKey && ["ArrowLeft", "ArrowRight", "ArrowUp", "ArrowDown", "Home", "End", "PageUp", "PageDown"].includes(event.key)) return;
    if ((event.metaKey || event.ctrlKey) && !event.altKey && key === "a") {
      event.preventDefault();
      const range = document.createRange();
      range.selectNodeContents(text);
      document.getSelection()?.removeAllRanges();
      document.getSelection()?.addRange(range);
      return;
    }
    if (["Meta", "Control", "Shift", "Alt"].includes(event.key)) return;
    document.getSelection()?.removeAllRanges();
    terminal.focus();
    // The first key after selecting belongs to the terminal as well. Subsequent
    // keypress/input/composition events go directly to its focused textarea.
    if (!terminal.textarea?.dispatchEvent(new KeyboardEvent("keydown", event))) event.preventDefault();
    event.stopPropagation();
    schedule();
  };
  const beforeInput = (event: InputEvent) => {
    // Mobile context-menu actions must never edit the displayed history.
    event.preventDefault();
    const data = event.inputType === "insertText" ? event.data
      : ["insertParagraph", "insertLineBreak"].includes(event.inputType) ? "\r"
      : event.inputType === "deleteContentBackward" ? "\x7f" : null;
    if (data) {
      terminal.input(data, true);
      document.getSelection()?.removeAllRanges();
      terminal.focus();
      schedule();
    }
  };
  // A copy shortcut can still target xterm's textarea after a mouse selection.
  terminal.attachCustomKeyEventHandler((event) => {
    if (copyModifier(event) && !event.altKey &&
      (event.key.toLowerCase() === "v" || (selected() && event.key.toLowerCase() === "c"))) return false;
    return true;
  });
  const mouseAccess = (event: KeyboardEvent) => {
    surface.style.pointerEvents = event.altKey ? "none" : "";
  };
  const blur = () => {
    surface.style.pointerEvents = "";
    end();
  };
  host.addEventListener("copy", copy);
  surface.addEventListener("paste", paste);
  surface.addEventListener("keydown", keydown);
  surface.addEventListener("beforeinput", beforeInput);
  surface.addEventListener("pointerdown", start);
  surface.addEventListener("click", click);
  surface.addEventListener("scroll", scroll);
  surface.addEventListener("touchstart", touchStart, { passive: true });
  surface.addEventListener("touchmove", touchMove, { passive: false });
  document.addEventListener("pointerup", end);
  document.addEventListener("pointercancel", end);
  document.addEventListener("pointermove", drag);
  document.addEventListener("selectionchange", selectionChanged);
  document.addEventListener("keydown", mouseAccess, true);
  document.addEventListener("keyup", mouseAccess, true);
  window.addEventListener("blur", blur);
  const subscriptions = [
    terminal.onWriteParsed(schedule),
    terminal.onResize(schedule),
    terminal.onScroll(syncScroll),
    terminal.onUserData(() => {
      // Input can also originate in xterm's textarea or attachment actions.
      if (selected()) {
        document.getSelection()?.removeAllRanges();
        schedule();
      }
    }),
  ];
  const observer = new ResizeObserver(schedule);
  observer.observe(screen);
  schedule();
  return {
    dispose() {
      disposed = true;
      window.clearTimeout(timer);
      window.cancelAnimationFrame(dragFrame);
      subscriptions.forEach((subscription) => subscription.dispose());
      observer.disconnect();
      host.removeEventListener("copy", copy);
      document.removeEventListener("pointerup", end);
      document.removeEventListener("pointercancel", end);
      document.removeEventListener("pointermove", drag);
      document.removeEventListener("selectionchange", selectionChanged);
      document.removeEventListener("keydown", mouseAccess, true);
      document.removeEventListener("keyup", mouseAccess, true);
      window.removeEventListener("blur", blur);
      surface.remove();
    },
  };
}
