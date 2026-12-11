import {
  ChangeEvent,
  DragEvent,
  useEffect,
  useLayoutEffect,
  useReducer,
  useRef,
  useState,
  type RefObject,
} from "react";
import { createPortal } from "react-dom";
import { Terminal as XTerm, type ITerminalOptions } from "@xterm/xterm";
import { FitAddon } from "@xterm/addon-fit";
import { SearchAddon } from "@xterm/addon-search";
import { WebLinksAddon } from "@xterm/addon-web-links";
import { WebglAddon } from "@xterm/addon-webgl";
import "@xterm/xterm/css/xterm.css";
import {
  APIError,
  api,
  type TerminalControlView,
  type TerminalResource,
} from "./api";
import {
  applyVTState,
  subscribeUserInput,
  supportedSnapshot,
  type VTState,
} from "./terminalAdapter";
import { newIdentity } from "./identity";
import { automaticNetworkDelay } from "./workspaceStream";
import { attachmentPath, filesFromTransfer, guardFileNavigation, isFileTransfer } from "./attachmentFiles";
import {
  inspectImage,
  MAX_BATCH_FILES,
  MAX_PENDING_BYTES,
} from "./terminalImages";
import { TerminalControlBanner } from "./TerminalControlBanner";
import { TerminalInputActions } from "./TerminalInputActions";
import { attachTerminalTextSelection } from "./terminalTextSelection";
import { readTerminalPresentation } from "./terminalPalette";
import { useOwnerTheme } from "./features/account/OwnerThemeProvider";
import { DropOverlay } from "./ui/DropOverlay";
import { PaperclipIcon } from "./WorkspaceIcons";
import { VoiceControl } from "./features/voice/VoiceControl";
import type { VoiceController, VoiceTarget } from "./features/voice/voiceController";
import { voiceAvailability } from "./features/voice/voiceSupport";
import {
  initialAttachmentControlState,
  terminalControlReducer,
  type AttachmentControlAction,
} from "./terminalControl";

type ImageResult = {
  id: string;
  name: string;
  path?: string;
  state: "queued" | "uploading" | "inserted" | "uploaded" | "error";
  message: string;
  target?: TerminalResource;
  retry?: { file: File; storageName: string };
};
type PickerCapture = {
  target: TerminalResource;
  inputRevision: number;
  transportRevision: number;
  snapshotRevision: number;
  controlRevision: number;
};
type PickerSelection = { captured: PickerCapture | null };
type ImageActions = {
  capture: () => PickerCapture | null;
  enqueue: (files: File[], selection?: PickerSelection) => void;
  insert: (result: ImageResult) => void;
  retry: (result: ImageResult) => void;
};
type VoiceActions = {
  capture: () => VoiceTarget | null;
  insert: (resource: unknown, text: string) => boolean;
};
export type TerminalVoice = { controller: VoiceController; openai: boolean };
const rememberedImages = new Map<string, ImageResult[]>();

export function terminalOptions(bufferedOutput: boolean): ITerminalOptions {
  return {
    cursorBlink: !bufferedOutput,
    // Docker's non-TTY execution stream uses bare LF characters. A native PTY
    // converts those to CRLF; without this option xterm keeps the old column
    // after every newline and renders the output as a diagonal staircase.
    convertEol: bufferedOutput,
    fontFamily:
      'ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, "Liberation Mono", monospace',
    fontSize: 14,
    lineHeight: 1.2,
    letterSpacing: 0,
    scrollback: 10000,
  };
}

export function Terminal({
  terminalId,
  resource,
  output,
  ariaLabel = "Sandbox terminal",
  onResource,
  onDisplayReady,
  allowImages = true,
  actionsTargetId,
  preserveFocusWithin,
  voice,
}: {
  terminalId?: string;
  resource?: TerminalResource;
  output?: string;
  ariaLabel?: string;
  onResource?: (terminal: TerminalResource) => void;
  onDisplayReady?: () => void;
  allowImages?: boolean;
  actionsTargetId?: string;
  preserveFocusWithin?: RefObject<HTMLElement | null>;
  /** Voice input; passed for live agent terminals only. */
  voice?: TerminalVoice;
}) {
  const container = useRef<HTMLDivElement>(null);
  const xterm = useRef<XTerm | null>(null);
  const { theme } = useOwnerTheme();
  const socketRef = useRef<WebSocket | null>(null);
  const [attachmentControl, dispatchControlRender] = useReducer(
    terminalControlReducer,
    initialAttachmentControlState,
  );
  const [dropActive, setDropActive] = useState(false);
  const [imageResults, setImageResults] = useState<ImageResult[]>(() =>
    terminalId ? (rememberedImages.get(terminalId) ?? []) : [],
  );
  const [attachReady, setAttachReady] = useState(false);
  const [actionsTarget, setActionsTarget] = useState<HTMLElement | null>(null);
  const imageActions = useRef<ImageActions | null>(null);
  const takeControlAction = useRef<() => void>(() => {});
  const picker = useRef<HTMLInputElement>(null);
  const pickerTarget = useRef<PickerCapture | null>(null);
  const pickerDialogOpen = useRef(false);
  const voiceActions = useRef<VoiceActions | null>(null);
  // Like pickerDialogOpen: a click on the Voice controls or the microphone
  // prompt moves focus away without revoking the captured paste target.
  const voiceFocusHold = useRef(0);
  const resourceRef = useRef(resource);
  resourceRef.current = resource;
  const renderedOutput = useRef(0);
  const onResourceRef = useRef(onResource);
  const onDisplayReadyRef = useRef(onDisplayReady);
  onResourceRef.current = onResource;
  onDisplayReadyRef.current = onDisplayReady;
  useEffect(() => {
    if (!actionsTargetId) return;
    setActionsTarget(document.getElementById(actionsTargetId));
  }, [actionsTargetId]);
  useLayoutEffect(() => {
    // The root palette has changed. Keep the existing terminal and transport.
    xterm.current?.setPresentationTheme(readTerminalPresentation());
  }, [theme]);
  useEffect(() => {
    if (!container.current) return;
    const terminal = new XTerm(terminalOptions(output !== undefined));
    xterm.current = terminal;
    renderedOutput.current = 0;
    const fit = new FitAddon();
    terminal.loadAddon(fit);
    terminal.loadAddon(new SearchAddon());
    terminal.loadAddon(new WebLinksAddon());
    terminal.open(container.current);
    terminal.setPresentationTheme(readTerminalPresentation());
    // WebGL renders a terminal as fixed cells instead of browser text nodes.
    // This avoids Chromium/macOS glyph-spacing artifacts where Codex's inverse
    // video spaces were displayed as stray letters while editing a prompt.
    if (output === undefined) {
      try {
        const webgl = new WebglAddon();
        webgl.onContextLoss(() => webgl.dispose());
        terminal.loadAddon(webgl);
      } catch {
        /* DOM fallback for browsers without WebGL2. */
      }
    }
    fit.fit();
    const textSelection = attachTerminalTextSelection(
      terminal,
      container.current,
    );
    if (!preserveFocusWithin?.current?.contains(document.activeElement)) terminal.focus();
    const protocol = location.protocol === "https:" ? "wss:" : "ws:";
    const clientKey = `pandbox.terminal-client.${terminalId}`;
    let clientId: string = newIdentity();
    try {
      const stored = sessionStorage.getItem(clientKey);
      const legacy = stored ? "" : (localStorage.getItem(clientKey) ?? "");
      clientId = stored || legacy || clientId;
      sessionStorage.setItem(clientKey, clientId);
      if (legacy) localStorage.removeItem(clientKey);
    } catch {
      /* Ephemeral identity is safe when storage is unavailable. */
    }
    let socket: WebSocket | null = null;
    let disposed = false;
    let reconnectTimer = 0;
    let stableTimer = 0;
    let handshakeTimer = 0;
    let reconnectAttempt = 0;
    let preparingAttachment = false;
    let attachmentAbort: AbortController | null = null;
    let attachmentTimer = 0;
    let requestedAccess: "acquire_or_resume" | "takeover" = "acquire_or_resume";
    let requestedEpoch = resource?.controller_epoch ?? 0;
    let attachmentOperation = newIdentity();
    let interactiveAttempt = false;
    let controlState = initialAttachmentControlState;
    let controlRevision = 0;
    const dispatchControl = (action: AttachmentControlAction) => {
      const previousGrant = controlState.view?.grant === true;
      controlState = terminalControlReducer(controlState, action);
      if (previousGrant !== (controlState.view?.grant === true))
        controlRevision++;
      dispatchControlRender(action);
      return controlState;
    };
    takeControlAction.current = () => {
      if (controlState.takeover === "pending") return;
      const current = resourceRef.current;
      if (!current) return;
      dispatchControl({ type: "takeover-start" });
      requestedAccess = "takeover";
      requestedEpoch =
        controlState.view?.controller_epoch ?? current.controller_epoch;
      attachmentOperation = newIdentity();
      interactiveAttempt = true;
      if (socketRef.current)
        socketRef.current.close(1000, "takeover requested");
      else openSocket();
    };
    let resizeFrame = 0;
    let lastDimensions = "";
    let displayReady = false;
    let runtimeDisplayLive = false;
    let activeSnapshotRevision = 0;
    let renderedSnapshotRevision = 0;
    let serverReadySnapshotRevision = 0;
    let supportsFocus = false;
    let transportRevision = 0;
    let snapshotRevision = 0;
    let terminalEnded = false;
    let inputRevision = 0;
    let lastFreeAcquireRevision = -1;
    let ownPaste = false;
    let pendingBytes = 0;
    let pendingFiles = 0;
    let processing = false;
    const uploads = new Set<AbortController>();
    const closeImageGate = () => {
      uploads.forEach((controller) => controller.abort());
      setDropActive(false);
    };
    const hasControl = () => controlState.view?.grant === true;
    const applyControlView = (view: TerminalControlView | undefined) => {
      if (!view) return;
      if (
        controlState.view &&
        view.control_revision < controlState.view.control_revision
      )
        return;
      dispatchControl({ type: "control", view });
      if (
        !view.grant &&
        view.state === "free" &&
        view.control_revision !== lastFreeAcquireRevision &&
        controlState.takeover !== "pending"
      ) {
        lastFreeAcquireRevision = view.control_revision;
        requestedAccess = "acquire_or_resume";
        requestedEpoch = view.controller_epoch;
        attachmentOperation = newIdentity();
        if (socket?.readyState === WebSocket.OPEN)
          socket.close(1000, "terminal control became free");
      }
    };
    type Captured = {
      target: TerminalResource;
      inputRevision: number;
      transportRevision: number;
      snapshotRevision: number;
      controlRevision: number;
      terminal: XTerm;
      socket: WebSocket;
    };
    type UploadItem = {
      id: string;
      name: string;
      file: File;
      storageName?: string;
    };
    type Batch = {
      items: UploadItem[];
      captured: Captured;
      autoPaste: boolean;
    };
    const batches: Batch[] = [];
    const sameTarget = (target: TerminalResource) => {
      const current = resourceRef.current;
      return Boolean(
        current &&
          current.id === target.id &&
          current.session_id === target.session_id &&
          current.generation === target.generation &&
          current.runtime_incarnation === target.runtime_incarnation &&
          current.state === "running" &&
          current.display_state === "live",
      );
    };
    const gate = () =>
      Boolean(
        resourceRef.current &&
          sameTarget(resourceRef.current) &&
          hasControl() &&
          displayReady &&
          runtimeDisplayLive &&
          !terminalEnded &&
          !disposed &&
          socket?.readyState === WebSocket.OPEN,
      );
    const capture = (): Captured | null =>
      gate() && socket
        ? {
            target: { ...resourceRef.current! },
            inputRevision,
            transportRevision,
            snapshotRevision,
            controlRevision,
            terminal,
            socket,
          }
        : null;
    const gateCaptured = (captured: Captured, ignoreInput = false) =>
      gate() &&
      captured.terminal === terminal &&
      captured.socket === socket &&
      captured.transportRevision === transportRevision &&
      captured.snapshotRevision === snapshotRevision &&
      captured.controlRevision === controlRevision &&
      sameTarget(captured.target) &&
      (ignoreInput || captured.inputRevision === inputRevision);
    const updateResult = (id: string, patch: Partial<ImageResult>) =>
      setImageResults((current) =>
        current.map((item) => (item.id === id ? { ...item, ...patch } : item)),
      );
    const pastePaths = (
      captured: Captured,
      results: ImageResult[],
      explicit = false,
    ) => {
      if (!gateCaptured(captured, explicit)) return false;
      ownPaste = true;
      try {
        results.forEach((result, index) => {
          if (index) captured.terminal.paste(" ");
          captured.terminal.paste(result.path!);
        });
      } finally {
        ownPaste = false;
      }
      return true;
    };
    const pasteText = (captured: Captured, text: string, explicit = false) => {
      if (!text || !gateCaptured(captured, explicit)) return false;
      ownPaste = true;
      try {
        captured.terminal.paste(text);
      } finally {
        ownPaste = false;
      }
      return true;
    };
    voiceActions.current = {
      // Captured at Start; the transcript passes the same gate with all
      // revisions, so any real input or terminal change prevents the paste.
      capture: () => {
        const captured = capture();
        if (!captured || !terminalId) return null;
        return {
          terminalId,
          resource: captured.target,
          paste: (text) => pasteText(captured, text),
          holdFocus: holdVoiceFocus,
        };
      },
      insert: (resource, text) => {
        const current = capture();
        return Boolean(
          current &&
            sameTarget(resource as TerminalResource) &&
            pasteText(current, text, true),
        );
      },
    };
    const processBatches = async () => {
      if (processing) return;
      processing = true;
      while (!disposed && batches.length) {
        const batch = batches.shift()!;
        const successful: ImageResult[] = [];
        for (const item of batch.items) {
          let retry: ImageResult["retry"] = item.storageName
            ? { file: item.file, storageName: item.storageName }
            : undefined;
          try {
            const image = item.storageName
              ? { file: item.file, storageName: item.storageName }
              : await inspectImage(item.file);
            retry = { file: image.file, storageName: image.storageName };
            if (disposed) break;
            if (!gateCaptured(batch.captured, true))
              throw new Error(
                "The terminal changed before the image could be uploaded.",
              );
            updateResult(item.id, {
              state: "uploading",
              retry,
              message: item.storageName ? "Retrying upload…" : "Uploading…",
            });
            const controller = new AbortController();
            uploads.add(controller);
            let response: { path: string };
            try {
              response = await api.uploadFile(
                batch.captured.target.session_id,
                image.storageName,
                image.file,
                controller.signal,
              );
            } finally {
              uploads.delete(controller);
            }
            const expected = attachmentPath(image.storageName);
            if (response.path !== expected)
              throw new Error(
                "The upload returned an unexpected attachment path.",
              );
            // A File is retained only while an upload can be retried. Explicitly
            // overwrite the merged retry field after the server accepts the bytes.
            const result: ImageResult = {
              id: item.id,
              name: item.name,
              path: expected,
              state: "uploaded",
              message: "Uploaded — insert when ready",
              target: batch.captured.target,
              retry: undefined,
            };
            updateResult(item.id, result);
            successful.push(result);
          } catch (reason) {
            if (!disposed)
              updateResult(item.id, {
                state: "error",
                retry,
                message:
                  reason instanceof DOMException && reason.name === "AbortError"
                    ? "Upload canceled."
                    : reason instanceof Error
                      ? reason.message
                      : "Image upload failed.",
              });
          }
        }
        if (
          batch.autoPaste &&
          successful.length &&
          pastePaths(batch.captured, successful)
        )
          successful.forEach((result) =>
            updateResult(result.id, {
              state: "inserted",
              message: "Inserted — confirm the image in Codex before sending.",
            }),
          );
        pendingBytes -= batch.items.reduce(
          (sum, item) => sum + item.file.size,
          0,
        );
        pendingFiles -= batch.items.length;
      }
      processing = false;
    };
    const schedule = (
      items: UploadItem[],
      captured: Captured,
      autoPaste: boolean,
    ) => {
      const bytes = items.reduce((sum, item) => sum + item.file.size, 0);
      if (
        pendingFiles + items.length > MAX_BATCH_FILES ||
        pendingBytes + bytes > MAX_PENDING_BYTES
      )
        return false;
      pendingFiles += items.length;
      pendingBytes += bytes;
      batches.push({ items, captured, autoPaste });
      return true;
    };
    const enqueue = (files: File[], selection?: PickerSelection) => {
      const capturedInput = selection?.captured;
      const currentCapture = capture();
      if (
        !currentCapture ||
        (selection && !capturedInput) ||
        (capturedInput &&
          (!sameTarget(capturedInput.target) ||
            capturedInput.inputRevision !== inputRevision ||
            capturedInput.transportRevision !== transportRevision ||
            capturedInput.snapshotRevision !== snapshotRevision ||
            capturedInput.controlRevision !== controlRevision))
      ) {
        setImageResults((current) => [
          ...current,
          {
            id: newIdentity(),
            name: "Images",
            state: "error",
            message: "This terminal is not ready for attachments.",
          },
        ]);
        return;
      }
      if (!files.length) return;
      const items = files.map((file) => ({
        id: newIdentity(),
        name: file.name || "Unnamed image",
        file,
      }));
      if (!schedule(items, currentCapture, true)) {
        setImageResults((current) => [
          ...current,
          {
            id: newIdentity(),
            name: "Images",
            state: "error",
            message:
              "Add at most 10 images and keep queued uploads under 50 MiB.",
          },
        ]);
        return;
      }
      setImageResults((current) => [
        ...current,
        ...items.map((item) => ({
          id: item.id,
          name: item.name,
          state: "queued" as const,
          message: "Checking image…",
          target: currentCapture.target,
        })),
      ]);
      void processBatches();
    };
    imageActions.current = {
      capture: () => {
        const value = capture();
        return value
          ? {
              target: value.target,
              inputRevision: value.inputRevision,
              transportRevision: value.transportRevision,
              snapshotRevision: value.snapshotRevision,
              controlRevision: value.controlRevision,
            }
          : null;
      },
      enqueue,
      insert: (result) => {
        const current = capture();
        if (
          !result.path ||
          !result.target ||
          !current ||
          !sameTarget(result.target)
        ) {
          updateResult(result.id, {
            message:
              "Return to the original live terminal to insert this image.",
          });
          return;
        }
        if (pastePaths(current, [result], true))
          updateResult(result.id, {
            state: "inserted",
            message: "Inserted — confirm the image in Codex before sending.",
          });
      },
      retry: (result) => {
        const current = capture();
        if (
          !result.retry ||
          !result.target ||
          !current ||
          !sameTarget(result.target)
        ) {
          updateResult(result.id, {
            message: "Return to the original live terminal to retry.",
          });
          return;
        }
        const { file, storageName } = result.retry;
        if (
          !schedule(
            [{ id: result.id, name: result.name, file, storageName }],
            current,
            false,
          )
        ) {
          updateResult(result.id, {
            message:
              "Wait until the upload queue has room (10 images and 50 MiB maximum).",
          });
          return;
        }
        updateResult(result.id, {
          state: "queued",
          message: "Waiting to retry…",
        });
        void processBatches();
      },
    };
    let notifiedReadyRevision = 0;
    const notifyDisplayReady = () => {
      if (displayReady && notifiedReadyRevision !== transportRevision) {
        notifiedReadyRevision = transportRevision;
        onDisplayReadyRef.current?.();
      }
    };
    let rendering = false;
    const renderQueue: Array<(done: () => void) => void> = [];
    const drainRenderQueue = () => {
      if (rendering || renderQueue.length === 0) return;
      rendering = true;
      const task = renderQueue.shift()!;
      task(() => {
        rendering = false;
        drainRenderQueue();
      });
    };
    const enqueueRender = (task: (done: () => void) => void) => {
      renderQueue.push(task);
      drainRenderQueue();
    };
    const writeFrame = (data: string) =>
      enqueueRender((done) =>
        terminal.write(
          Uint8Array.from(atob(data), (value) => value.charCodeAt(0)),
          done,
        ),
      );
    const updateInputGate = () => {
      terminal.options.disableStdin = !(
        hasControl() &&
        displayReady &&
        runtimeDisplayLive
      );
    };
    const displayPauseMessage = (reason = "") => {
      const detail =
        reason === "parser_boundary_unavailable"
          ? "Waiting for the current terminal sequence to finish."
          : "The terminal display is recovering.";
      return `${detail} Input is temporarily paused.`;
    };
    const pauseDisplay = (reason = "") => {
      runtimeDisplayLive = false;
      displayReady = false;
      serverReadySnapshotRevision = 0;
      dispatchControl({ type: "paused", reason: displayPauseMessage(reason) });
      updateInputGate();
    };
    const updateDisplayReady = () => {
      displayReady =
        activeSnapshotRevision > 0 &&
        renderedSnapshotRevision === activeSnapshotRevision &&
        runtimeDisplayLive &&
        serverReadySnapshotRevision === activeSnapshotRevision;
      if (displayReady) dispatchControl({ type: "ready" });
      updateInputGate();
      notifyDisplayReady();
    };
    updateInputGate();
    const sendFocus = (focused: boolean) => {
      if (
        supportsFocus &&
        hasControl() &&
        displayReady &&
        runtimeDisplayLive &&
        socket?.readyState === WebSocket.OPEN
      )
        socket.send(JSON.stringify({ type: "focus", focused }));
    };
    const sendResize = () => {
      window.cancelAnimationFrame(resizeFrame);
      resizeFrame = window.requestAnimationFrame(() => {
        // A viewer must preserve the authoritative PTY grid restored by the
        // runtime. Only its controller may fit and publish a new grid.
        if (!hasControl() || !displayReady || !runtimeDisplayLive) return;
        fit.fit();
        const dimensions = `${terminal.cols}x${terminal.rows}`;
        if (
          dimensions === lastDimensions ||
          socket?.readyState !== WebSocket.OPEN
        )
          return;
        lastDimensions = dimensions;
        socket.send(
          JSON.stringify({
            type: "resize",
            columns: terminal.cols,
            rows: terminal.rows,
          }),
        );
      });
    };
    const scheduleReconnect = (minimumDelay = 0) => {
      if (
        disposed ||
        terminalEnded ||
        !terminalId ||
        reconnectTimer ||
        preparingAttachment ||
        socket?.readyState === WebSocket.CONNECTING ||
        socket?.readyState === WebSocket.OPEN
      )
        return;
      const delay = Math.max(
        minimumDelay,
        Math.min(30_000, 1000 * 2 ** Math.min(reconnectAttempt++, 5)),
      );
      reconnectTimer = window.setTimeout(() => {
        reconnectTimer = 0;
        if (
          disposed ||
          terminalEnded ||
          preparingAttachment ||
          socket?.readyState === WebSocket.CONNECTING ||
          socket?.readyState === WebSocket.OPEN
        )
          return;
        void openSocket();
      }, delay);
    };
    type AttachmentIntent = {
      access: "acquire_or_resume" | "takeover";
      epoch: number;
      operation: string;
    };
    const finishAttachment = (
      prepared: Awaited<ReturnType<typeof api.prepareTerminalAttachment>>,
      intent: AttachmentIntent,
    ) => {
      const currentResource = resourceRef.current;
      preparingAttachment = false;
      attachmentAbort = null;
      window.clearTimeout(attachmentTimer);
      attachmentTimer = 0;
      if (
        disposed ||
        !terminalId ||
        !currentResource ||
        currentResource.id !== prepared.attachment.terminal_id ||
        currentResource.generation !== prepared.attachment.generation
      )
        return;
      // Readiness belongs to one transport and one completed snapshot. Never
      // inherit authority from the socket that just disappeared.
      const revision = ++transportRevision;
      dispatchControl({ type: "connecting" });
      displayReady = false;
      runtimeDisplayLive = false;
      activeSnapshotRevision = 0;
      renderedSnapshotRevision = 0;
      serverReadySnapshotRevision = 0;
      supportsFocus = false;
      updateInputGate();
      const next = new WebSocket(
        `${protocol}//${location.host}/v1/terminals/${encodeURIComponent(terminalId)}/attach?client_id=${encodeURIComponent(clientId)}&control_operation_id=${encodeURIComponent(prepared.attachment.id)}&desired_access=${encodeURIComponent(intent.access)}&expected_controller_epoch=${intent.epoch}&access=control`,
        "pandbox.terminal.v2",
      );
      socket = next;
      socketRef.current = next;
      next.binaryType = "arraybuffer";
      handshakeTimer = window.setTimeout(() => {
        if (
          disposed ||
          socket !== next ||
          next.readyState !== WebSocket.CONNECTING
        )
          return;
        socket = null;
        next.close();
        scheduleReconnect();
      }, 10_000);
      next.addEventListener("open", () => {
        if (disposed || socket !== next) {
          next.close();
          return;
        }
        window.clearTimeout(handshakeTimer);
        handshakeTimer = 0;
        lastDimensions = "";
        window.clearTimeout(stableTimer);
        stableTimer = window.setTimeout(() => {
          reconnectAttempt = 0;
        }, 10000);
      });
      next.addEventListener("message", (event) => {
        try {
          const message = JSON.parse(String(event.data)) as {
            type?: string;
            code?: string;
            message?: string;
            data?: string;
            cols?: number;
            rows?: number;
            scrollback?: number;
            snapshot_revision?: number;
            controller_epoch?: number;
            display_state?: TerminalResource["display_state"];
            controller?: boolean;
            control?: TerminalControlView;
            terminal?: TerminalResource & { controller_id?: string };
            snapshot_format?: string;
            xterm_version?: string;
            vt_profile?: string;
            vt_defaults?: VTState;
            vt_state?: VTState;
          };
          if (
            (message.type === "terminal.snapshot.chunk" ||
              message.type === "terminal.output") &&
            message.data
          )
            writeFrame(message.data);
          if (message.type === "terminal.snapshot.begin") {
            // This must happen before the queued reset/write work: the old
            // display may still be rendering when a replacement snapshot begins.
            displayReady = false;
            if (
              message.xterm_version !== "6.0.0+pandbox.6"
            ) {
              next.close(1003, "invalid terminal VT state");
              return;
            }
            const currentWire =
              message.xterm_version === "6.0.0+pandbox.6" &&
              Number.isInteger(message.snapshot_revision) &&
              message.snapshot_revision! >= 1;
            if (!currentWire) {
              next.close(1003, "invalid terminal snapshot revision");
              return;
            }
            dispatchControl({ type: "snapshot", view: message.control });
            applyControlView(message.control);
            serverReadySnapshotRevision = 0;
            runtimeDisplayLive = message.terminal?.display_state !== "paused";
            if (!runtimeDisplayLive)
              dispatchControl({
                type: "paused",
                reason: displayPauseMessage(
                  message.terminal?.display_reason || "",
                ),
                view: message.control,
              });
            updateInputGate();
            closeImageGate();
            const currentSnapshot = ++snapshotRevision;
            activeSnapshotRevision = message.snapshot_revision!;
            enqueueRender((done) => {
              if (
                disposed ||
                socket !== next ||
                revision !== transportRevision ||
                currentSnapshot !== snapshotRevision
              ) {
                done();
                return;
              }
              if (!supportedSnapshot(message.snapshot_format)) {
                next.close(1003, "unsupported terminal snapshot");
                done();
                return;
              }
              supportsFocus = true;
              if (
                !currentWire ||
                message.vt_profile !== "pandbox.vt.v1" ||
                !message.vt_state ||
                !message.vt_defaults
              ) {
                next.close(1003, "invalid terminal VT state");
                done();
                return;
              }
              if (
                Number.isInteger(message.scrollback) &&
                message.scrollback! > 0 &&
                message.scrollback! <= 1_000_000
              )
                terminal.options.scrollback = message.scrollback!;
              if (message.cols && message.rows)
                terminal.resize(message.cols, message.rows);
              applyVTState(
                terminal,
                message.vt_state!,
                message.vt_defaults!,
                done,
              );
            });
          }
          if (message.type === "terminal.snapshot.end") {
            const currentSnapshot = snapshotRevision;
            const wireSnapshotRevision = message.snapshot_revision;
            if (
              activeSnapshotRevision < 1 ||
              wireSnapshotRevision !== activeSnapshotRevision
            ) {
              next.close(1003, "invalid terminal snapshot revision");
              return;
            }
            enqueueRender((done) => {
              const matchingRevision =
                wireSnapshotRevision === activeSnapshotRevision;
              if (
                !disposed &&
                socket === next &&
                revision === transportRevision &&
                currentSnapshot === snapshotRevision &&
                matchingRevision
              ) {
                renderedSnapshotRevision = activeSnapshotRevision;
                updateDisplayReady();
                if (displayReady && hasControl()) {
                  sendResize();
                  sendFocus(document.activeElement === terminal.textarea);
                }
              }
              done();
            });
          }
          if (
            (message.type === "terminal.snapshot.resize" ||
              message.type === "terminal.resize") &&
            message.cols &&
            message.rows
          )
            enqueueRender((done) => {
              terminal.resize(message.cols!, message.rows!);
              done();
            });
          if (message.type === "terminal.attach.result") {
            if (intent.operation === attachmentOperation) {
              requestedAccess = "acquire_or_resume";
              attachmentOperation = newIdentity();
            }
            if (message.control) applyControlView(message.control);
            updateDisplayReady();
            if (displayReady && hasControl()) {
              sendResize();
              sendFocus(document.activeElement === terminal.textarea);
            }
          }
          if (
            message.type === "terminal.snapshot.ready" &&
            message.snapshot_revision === activeSnapshotRevision
          ) {
            if (intent.operation === attachmentOperation) {
              requestedAccess = "acquire_or_resume";
              attachmentOperation = newIdentity();
            }
            serverReadySnapshotRevision = message.snapshot_revision;
            runtimeDisplayLive = message.display_state === "live";
            if (message.control) applyControlView(message.control);
            updateDisplayReady();
            if (displayReady)
              dispatchControl({ type: "ready", view: message.control });
            if (displayReady && hasControl()) {
              sendResize();
              sendFocus(document.activeElement === terminal.textarea);
            }
          }
          if (
            message.type === "terminal.state" &&
            message.terminal?.display_state === "live"
          ) {
            runtimeDisplayLive = true;
            updateDisplayReady();
            enqueueRender((done) => {
              sendResize();
              done();
            });
          }
          if (
            message.type === "terminal.state" &&
            message.terminal?.display_state === "paused"
          ) {
            closeImageGate();
            pauseDisplay(message.terminal.display_reason || "");
          }
          if (message.type === "error" && message.code === "display_paused") {
            closeImageGate();
            pauseDisplay(
              "The terminal display is recovering. Input is temporarily paused.",
            );
          }
          if (
            message.type === "error" &&
            message.code === "control_intent_expired" &&
            intent.operation === attachmentOperation
          ) {
            requestedAccess = "acquire_or_resume";
            requestedEpoch =
              controlState.view?.controller_epoch ??
              resourceRef.current?.controller_epoch ??
              intent.epoch;
            attachmentOperation = newIdentity();
            if (intent.access === "takeover") {
              dispatchControl({
                type: "takeover-error",
                message: "The control request expired. Try again.",
              });
            } else {
              dispatchControl({ type: "connecting" });
            }
            next.close(1000, "terminal control intent expired");
          }
          if (message.type === "error" && message.code === "stale_controller") {
            dispatchControl({
              type: "takeover-error",
              invalidateGrant: true,
              message:
                "Terminal control changed. Review the current owner and try again.",
            });
            closeImageGate();
            updateInputGate();
          }
          if (
            message.type === "error" &&
            message.code !== "display_paused" &&
            message.code !== "stale_controller" &&
            controlState.takeover === "pending"
          ) {
            dispatchControl({
              type: "takeover-error",
              message:
                typeof message.message === "string"
                  ? message.message
                  : "Control could not be transferred.",
            });
          }

          if (
            message.type === "terminal.state" &&
            message.control !== undefined
          ) {
            if (message.control) applyControlView(message.control);
            if (!hasControl()) closeImageGate();
            updateDisplayReady();
          }
          if (message.terminal?.state) {
            terminalEnded = message.terminal.state === "ended";
            resourceRef.current = message.terminal;
            onResourceRef.current?.(message.terminal);
          }
        } catch {
          terminal.write("\r\n\x1b[31mInvalid terminal frame.\x1b[0m\r\n");
        }
      });
      next.addEventListener("close", () => {
        if (disposed || socket !== next) return;
        // Close the input gate synchronously, before reconnect/probe work.
        displayReady = false;
        activeSnapshotRevision = 0;
        renderedSnapshotRevision = 0;
        serverReadySnapshotRevision = 0;
        if (controlState.takeover === "pending")
          dispatchControl({ type: "connecting" });
        else dispatchControl({ type: "disconnected" });
        runtimeDisplayLive = false;
        supportsFocus = false;
        updateInputGate();
        closeImageGate();
        transportRevision++;
        window.clearTimeout(handshakeTimer);
        handshakeTimer = 0;
        window.clearTimeout(stableTimer);
        socket = null;
        socketRef.current = null;
        scheduleReconnect();
      });
    };
    const openSocket = () => {
      const currentResource = resourceRef.current;
      if (
        disposed ||
        !terminalId ||
        !currentResource ||
        preparingAttachment ||
        socket?.readyState === WebSocket.CONNECTING ||
        socket?.readyState === WebSocket.OPEN
      )
        return;
      if (reconnectAttempt > 0 && !interactiveAttempt) {
        // A recovered PTY costs one HTTP preparation plus one WS handshake.
        // Share the origin-wide automatic recovery budget with Workspace.
        const budgetDelay = automaticNetworkDelay(Date.now(), 2);
        if (budgetDelay > 0) {
          reconnectTimer = window.setTimeout(() => {
            reconnectTimer = 0;
            if (!disposed) openSocket();
          }, budgetDelay);
          return;
        }
      }
      interactiveAttempt = false;
      preparingAttachment = true;
      const intent: AttachmentIntent = {
        access: requestedAccess,
        epoch: requestedEpoch,
        operation: attachmentOperation,
      };
      const controller = new AbortController();
      attachmentAbort = controller;
      attachmentTimer = window.setTimeout(() => controller.abort(), 5_000);
      try {
        const result = api.prepareTerminalAttachment(
          currentResource,
          clientId,
          intent.access,
          intent.operation,
          intent.epoch,
          controller.signal,
        ) as
          | ReturnType<typeof api.prepareTerminalAttachment>
          | Awaited<ReturnType<typeof api.prepareTerminalAttachment>>;
        if (result && typeof (result as Promise<unknown>).then === "function")
          void (
            result as ReturnType<typeof api.prepareTerminalAttachment>
          ).then(
            (value) => {
              if (attachmentAbort !== controller) return;
              finishAttachment(value, intent);
            },
            (reason) => {
              if (attachmentAbort !== controller) return;
              preparingAttachment = false;
              attachmentAbort = null;
              window.clearTimeout(attachmentTimer);
              attachmentTimer = 0;
              if (!disposed && intent.access === "takeover") {
                dispatchControl({
                  type: "takeover-error",
                  message:
                    reason instanceof Error
                      ? reason.message
                      : "Control could not be transferred.",
                });
              }
              if (!disposed)
                scheduleReconnect(
                  reason instanceof APIError ? reason.retryAfterMs : 0,
                );
            },
          );
        else
          finishAttachment(
            result as Awaited<ReturnType<typeof api.prepareTerminalAttachment>>,
            intent,
          );
      } catch (reason) {
        if (attachmentAbort !== controller) return;
        preparingAttachment = false;
        attachmentAbort = null;
        window.clearTimeout(attachmentTimer);
        attachmentTimer = 0;
        if (!disposed) {
          if (intent.access === "takeover") {
            dispatchControl({
              type: "takeover-error",
              message:
                reason instanceof Error
                  ? reason.message
                  : "Control could not be transferred.",
            });
          }
          scheduleReconnect();
        }
      }
    };
    openSocket();
    const input = subscribeUserInput(terminal, (data) => {
      if (!ownPaste) inputRevision++;
      if (
        hasControl() &&
        displayReady &&
        runtimeDisplayLive &&
        socket?.readyState === WebSocket.OPEN
      )
        socket.send(data);
    });
    const focus = () => sendFocus(true);
    const revokeAutomaticPaste = (hidden = false) => {
      if (!pickerDialogOpen.current && (hidden || voiceFocusHold.current === 0))
        inputRevision++;
    };
    const blur = () => {
      revokeAutomaticPaste();
      sendFocus(false);
    };
    let touchY: number | null = null;
    let touchRemainder = 0;
    let ownsTouchScroll = false;
    const resetTouchScroll = () => {
      touchY = null;
      touchRemainder = 0;
      ownsTouchScroll = false;
    };
    const startTouchScroll = (event: TouchEvent) => {
      const target = event.target;
      ownsTouchScroll = Boolean(
        event.touches.length === 1 &&
          target instanceof Element &&
          target.closest(".xterm-screen"),
      );
      if (!ownsTouchScroll) {
        resetTouchScroll();
        return;
      }
      touchY = event.touches[0].clientY;
      touchRemainder = 0;
    };
    const moveTouchScroll = (event: TouchEvent) => {
      if (!ownsTouchScroll || touchY === null || event.touches.length !== 1) {
        resetTouchScroll();
        return;
      }
      const nextY = event.touches[0].clientY;
      touchRemainder += nextY - touchY;
      touchY = nextY;
      const screenHeight =
        terminal.element
          ?.querySelector<HTMLElement>(".xterm-screen")
          ?.getBoundingClientRect().height ??
        container.current?.clientHeight ??
        0;
      const lineHeight = screenHeight / Math.max(terminal.rows, 1);
      if (lineHeight > 0) {
        const lines = Math.trunc(touchRemainder / lineHeight);
        if (lines !== 0) {
          terminal.scrollLines(-lines);
          touchRemainder -= lines * lineHeight;
        }
      }
      event.preventDefault();
    };
    container.current.addEventListener("focusin", focus);
    container.current.addEventListener("focusout", blur);
    container.current.addEventListener("touchstart", startTouchScroll, {
      passive: true,
    });
    container.current.addEventListener("touchmove", moveTouchScroll, {
      passive: false,
    });
    container.current.addEventListener("touchend", resetTouchScroll);
    container.current.addEventListener("touchcancel", resetTouchScroll);
    const observer = new ResizeObserver(sendResize);
    observer.observe(container.current);
    const resumeReconnect = () => {
      if (document.visibilityState === "visible") {
        if (!socket) scheduleReconnect();
      } else revokeAutomaticPaste(true);
    };
    document.addEventListener("visibilitychange", resumeReconnect);
    const windowBlur = () => revokeAutomaticPaste();
    window.addEventListener("blur", windowBlur);
    const releaseFileNavigation = allowImages ? guardFileNavigation() : undefined;
    const clearDrag = (event: globalThis.DragEvent) => {
      if (!event.relatedTarget) setDropActive(false);
    };
    window.addEventListener("dragleave", clearDrag);
    window.addEventListener("dragend", clearDrag);
    const readyTimer = window.setInterval(() => {
      const ready = gate();
      setAttachReady((current) => (current === ready ? current : ready));
    }, 100);
    return () => {
      disposed = true;
      attachmentAbort?.abort();
      window.clearTimeout(attachmentTimer);
      takeControlAction.current = () => {};
      uploads.forEach((controller) => controller.abort());
      batches.length = 0;
      imageActions.current = null;
      voiceActions.current = null;
      window.clearInterval(readyTimer);
      pickerDialogOpen.current = false;
      pickerTarget.current = null;
      releaseFileNavigation?.();
      window.removeEventListener("dragleave", clearDrag);
      window.removeEventListener("dragend", clearDrag);
      window.removeEventListener("blur", windowBlur);
      observer.disconnect();
      document.removeEventListener("visibilitychange", resumeReconnect);
      container.current?.removeEventListener("focusin", focus);
      container.current?.removeEventListener("focusout", blur);
      container.current?.removeEventListener("touchstart", startTouchScroll);
      container.current?.removeEventListener("touchmove", moveTouchScroll);
      container.current?.removeEventListener("touchend", resetTouchScroll);
      container.current?.removeEventListener("touchcancel", resetTouchScroll);
      window.clearTimeout(reconnectTimer);
      window.clearTimeout(stableTimer);
      window.clearTimeout(handshakeTimer);
      window.cancelAnimationFrame(resizeFrame);
      input.dispose();
      textSelection.dispose();
      socket?.close();
      socketRef.current = null;
      terminal.dispose();
      xterm.current = null;
    };
  }, [terminalId, output === undefined, allowImages, preserveFocusWithin]);
  useEffect(() => {
    if (!xterm.current || output === undefined) return;
    if (output.length < renderedOutput.current) {
      xterm.current.clear();
      renderedOutput.current = 0;
    }
    const next = output.slice(renderedOutput.current);
    if (next) xterm.current.write(next);
    renderedOutput.current = output.length;
  }, [output]);
  useEffect(() => {
    if (!terminalId) return;
    const recentInserted = new Set(
      imageResults
        .filter((result) => result.state === "inserted")
        .slice(-5)
        .map((result) => result.id),
    );
    rememberedImages.set(
      terminalId,
      imageResults
        .filter(
          (result) =>
            result.path &&
            (result.state === "uploaded" || recentInserted.has(result.id)),
        )
        .map((result) => ({ ...result, retry: undefined })),
    );
  }, [terminalId, imageResults]);
  const recentInserted = new Set(
    imageResults
      .filter((result) => result.state === "inserted")
      .slice(-5)
      .map((result) => result.id),
  );
  const visibleImageResults = imageResults.filter(
    (result) => result.state !== "inserted" || recentInserted.has(result.id),
  );
  const supportedTransfer = (transfer: DataTransfer) =>
    isFileTransfer(transfer) ||
    Array.from(transfer.types ?? []).some(
      (type) => type === "text/uri-list" || type === "text/html",
    );
  const onDragEnter = (event: DragEvent<HTMLDivElement>) => {
    if (!allowImages || !supportedTransfer(event.dataTransfer) || !attachReady)
      return;
    event.preventDefault();
    event.stopPropagation();
    setDropActive(true);
  };
  const onDragOver = (event: DragEvent<HTMLDivElement>) => {
    if (!allowImages || !supportedTransfer(event.dataTransfer) || !attachReady)
      return;
    event.preventDefault();
    event.stopPropagation();
    event.dataTransfer.dropEffect = "copy";
  };
  const onDragLeave = (event: DragEvent<HTMLDivElement>) => {
    if (event.currentTarget.contains(event.relatedTarget as Node | null))
      return;
    setDropActive(false);
  };
  const onDrop = (event: DragEvent<HTMLDivElement>) => {
    if (!allowImages || !supportedTransfer(event.dataTransfer)) return;
    event.preventDefault();
    event.stopPropagation();
    setDropActive(false);
    const extracted = filesFromTransfer(event.dataTransfer);
    if (extracted.urlOnly)
      setImageResults((current) => [
        ...current,
        {
          id: newIdentity(),
          name: "Web image",
          state: "error",
          message: "Save the image, then drop the file.",
        },
      ]);
    else imageActions.current?.enqueue(extracted.files);
  };
  const holdVoiceFocus = () => {
    voiceFocusHold.current++;
    let held = true;
    return () => {
      if (!held) return;
      held = false;
      voiceFocusHold.current--;
    };
  };
  // Pointer down moves focus before the click; release after the click ran.
  const holdForVoiceControl = () => {
    const release = holdVoiceFocus();
    const done = () => {
      window.removeEventListener("pointerup", done, true);
      window.removeEventListener("pointercancel", done, true);
      window.setTimeout(release, 0);
    };
    window.addEventListener("pointerup", done, true);
    window.addEventListener("pointercancel", done, true);
  };
  const pick = () => {
    if (!picker.current) return;
    pickerTarget.current = imageActions.current?.capture() ?? null;
    pickerDialogOpen.current = true;
    picker.current.click();
  };
  const picked = (event: ChangeEvent<HTMLInputElement>) => {
    const captured = pickerTarget.current;
    pickerDialogOpen.current = false;
    pickerTarget.current = null;
    imageActions.current?.enqueue(Array.from(event.target.files ?? []), {
      captured,
    });
    event.target.value = "";
  };
  const canceledPick = () => {
    pickerDialogOpen.current = false;
    pickerTarget.current = null;
  };
  useEffect(() => {
    const input = picker.current;
    if (!input) return;
    input.addEventListener("cancel", canceledPick);
    return () => input.removeEventListener("cancel", canceledPick);
  }, [resource]);
  return (
    <div
      className="terminal-shell"
      onDragEnter={onDragEnter}
      onDragOver={onDragOver}
      onDragLeave={onDragLeave}
      onDrop={onDrop}
    >
      {resource && (
        <TerminalControlBanner
          state={attachmentControl}
          onTakeControl={() => takeControlAction.current()}
        />
      )}
      <div className="terminal-viewport">
        <div className="terminal" ref={container} aria-label={ariaLabel} />
        {dropActive && <DropOverlay label="Drop images to attach" icon={<PaperclipIcon aria-hidden="true" />} />}
      </div>
      {resource &&
        allowImages &&
        (() => {
          const actions = (
            <TerminalInputActions
              ready={attachReady}
              picker={picker}
              images={visibleImageResults}
              onPick={pick}
              onPicked={picked}
              onInsert={(id) => {
                const result = visibleImageResults.find(
                  (item) => item.id === id,
                );
                if (result) imageActions.current?.insert(result);
              }}
              onRetry={(id) => {
                const result = visibleImageResults.find(
                  (item) => item.id === id,
                );
                if (result) imageActions.current?.retry(result);
              }}
              voice={
                voice && terminalId ? (
                  <VoiceControl
                    controller={voice.controller}
                    availability={voiceAvailability(voice.openai)}
                    ready={attachReady}
                    terminalId={terminalId}
                    capture={() => voiceActions.current?.capture() ?? null}
                    insert={(result) => (text) =>
                      voiceActions.current?.insert(result.resource, text) ??
                      false
                    }
                    onControlPointerDown={holdForVoiceControl}
                    onControlAction={() => xterm.current?.focus()}
                  />
                ) : undefined
              }
            />
          );
          return actionsTargetId
            ? actionsTarget
              ? createPortal(actions, actionsTarget)
              : null
            : actions;
        })()}
    </div>
  );
}
