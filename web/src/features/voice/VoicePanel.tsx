import { useRef, useState, type Ref } from "react";
import { createPortal } from "react-dom";
import { CloseIcon } from "../../WorkspaceIcons";
import { Button } from "../../ui/Button";
import { TextArea } from "../../ui/Input";
import type { VoiceController } from "./voiceController";
import type { VoiceResult, VoiceSnapshot } from "./voiceTypes";
import { useRecordingTime, useVoiceSnapshot } from "./useVoice";
import { useDockInDialogTabCycle } from "./voiceDockFocus";
import "./voice.css";

type Insert = (result: VoiceResult) => (text: string) => boolean;

/** Status and results; also shown in the dock when no terminal shows Voice. */
export function VoicePanel({
  controller,
  canInsert,
  insert,
  onAction = () => {},
  docked = false,
  resultsOnly = false,
  ref,
}: {
  controller: VoiceController;
  canInsert: (result: VoiceResult) => boolean;
  insert?: Insert;
  onAction?: () => void;
  docked?: boolean;
  resultsOnly?: boolean;
  ref?: Ref<HTMLElement>;
}) {
  const snapshot = useVoiceSnapshot(controller);
  const act = (action: () => void) => () => {
    action();
    onAction();
  };
  return (
    <section ref={ref} className={`attachment-popover voice-popover${docked ? " voice-dock" : ""}`} aria-label="Voice input">
      <div className="attachment-popover-heading"><strong>Voice input</strong></div>
      {docked && snapshot.notice && <p className="voice-status" role="status">{snapshot.notice}</p>}
      {!resultsOnly && <VoiceStatus controller={controller} snapshot={snapshot} act={act} />}
      {snapshot.results.map((result) => (
        <VoiceResultItem key={result.id} controller={controller} result={result} insert={insert && canInsert(result) ? insert : undefined} act={act} />
      ))}
    </section>
  );
}

type Act = (action: () => void) => () => void;

function VoiceStatus({ controller, snapshot, act }: { controller: VoiceController; snapshot: VoiceSnapshot; act: Act }) {
  const time = useRecordingTime(snapshot);
  const cancel = (label: string) => <button type="button" className="small secondary" onClick={act(() => controller.cancel())}>{label}</button>;
  switch (snapshot.phase) {
    case "permission":
      return <div className="voice-status"><span>Allow microphone access to dictate.</span>{cancel("Cancel")}</div>;
    case "recording":
      return (
        <div className="voice-status">
          <span>Recording {time.elapsed} / {time.limit}. Press Esc to cancel.</span>
          <button type="button" className="small" onClick={act(() => controller.stop())}>Stop</button>
          {cancel("Cancel")}
        </div>
      );
    case "transcribing":
      return <div className="voice-status"><span>{snapshot.message || "Transcribing…"}</span>{cancel("Cancel")}</div>;
    case "error":
      return <div className="voice-status"><span role="alert">{snapshot.message}</span>
        {snapshot.hasDraft ? <VoiceRecoveryActions controller={controller} act={act} /> : cancel("Dismiss")}
      </div>;
  }
  return null;
}

export function VoiceRecoveryActions({ controller, act }: { controller: VoiceController; act: Act }) {
  return <>
    <Button appearance="compact" onClick={act(() => controller.retry())}>Retry</Button>
    <Button appearance="compact" variant="link" onClick={act(() => controller.download())}>Download recording</Button>
    <Button appearance="compact" variant="link" onClick={act(() => void controller.deleteRecording())}>Delete</Button>
  </>;
}

function VoiceResultItem({ controller, result, insert, act }: { controller: VoiceController; result: VoiceResult; insert?: Insert; act: Act }) {
  const [message, setMessage] = useState("");
  const target = result.conversation ? "conversation" : "terminal";
  const copy = async () => {
    try {
      await navigator.clipboard.writeText(result.text);
      controller.usedResult(result.id, "Copied.");
    } catch {
      setMessage("Copy failed. Select the text and copy it.");
    }
  };
  const insertResult = act(() => {
    if (!insert || !controller.insert(result.id, insert(result)))
      setMessage(`Return to the original live ${target} to insert this text.`);
  });
  return (
    <div className="voice-result">
      <small>{result.terminalId ? `Not inserted automatically because the ${target} changed.`
        : "Copy this transcription into the input you want to use."}</small>
      <TextArea readOnly value={result.text} aria-label="Transcribed text" rows={3} />
      <div className="voice-result-actions">
        {result.terminalId && <button type="button" className="small" disabled={!insert} title={insert ? `Insert into the ${target} without sending` : `Open the original ${target} to insert`} onClick={insertResult}>Insert</button>}
        <button type="button" className="small secondary" onClick={() => void copy()}>Copy</button>
        <button type="button" className="attachment-popover-close" aria-label="Dismiss transcribed text" onClick={act(() => controller.dismiss(result.id))}><CloseIcon /></button>
      </div>
      {message ? <small role="status">{message}</small> : null}
    </div>
  );
}

/**
 * Keeps Stop, Cancel, Copy and results reachable when no agent terminal
 * shows Voice, or when a dialog or the mobile menu makes the workspace inert.
 * While access is suspended (sign-in or identity verification) it shows
 * nothing, like the rest of the protected workspace.
 */
export function VoiceDock({ controller, blocked, concealed = false }: { controller: VoiceController; blocked: boolean; concealed?: boolean }) {
  const snapshot = useVoiceSnapshot(controller);
  const panel = useRef<HTMLElement>(null);
  const idle = snapshot.phase === "idle" && !snapshot.results.length;
  const shown = !concealed && (!idle || !!snapshot.notice) && (snapshot.controls === 0 || blocked);
  useDockInDialogTabCycle(panel, shown && !idle);
  if (!shown) return null;
  // Rendered at the document root above every dialog layer, including nested confirmations.
  return createPortal(<VoicePanel ref={panel} controller={controller} canInsert={() => false} docked />, document.body);
}
