import { useEffect } from "react";
import { MicrophoneIcon } from "../../WorkspaceIcons";
import { NOTICE_MS, type VoiceController } from "./voiceController";
import type { VoiceAvailability } from "./voiceSupport";
import type { VoiceResult, VoiceSnapshot, VoiceTarget } from "./voiceTypes";
import { VoicePanel } from "./VoicePanel";
import { useElapsed, useTransientFlag, useVoiceSnapshot } from "./useVoice";

type Props = {
  controller: VoiceController;
  availability: VoiceAvailability;
  ready: boolean;
  terminalId: string;
  capture: () => VoiceTarget | null;
  /** Explicit insert into this terminal only when it is the result's original. */
  insert: (result: VoiceResult) => (text: string) => boolean;
  onControlPointerDown: () => void;
  onControlAction: () => void;
};

/** The Voice button of one agent terminal plus its status popover. */
export function VoiceControl(props: Props) {
  const { controller, availability, terminalId, onControlAction } = props;
  const snapshot = useVoiceSnapshot(controller);
  const [notReady, setNotReady] = useTransientFlag(NOTICE_MS);
  useEffect(() => controller.attachControl(), [controller]);
  const active = snapshot.phase !== "idle";
  if (!availability.enabled && !active && !snapshot.results.length && !snapshot.notice)
    return <VoiceButton label="Voice" title={availability.reason} disabled />;
  const start = () => {
    const target = availability.enabled ? props.capture() : null;
    setNotReady(!target);
    if (target) controller.start(target, availability.mimeType);
  };
  return (
    <div className="voice-control" onPointerDown={props.onControlPointerDown}>
      <PrimaryButton {...props} snapshot={snapshot} start={start} />
      {snapshot.notice || notReady ? (
        <p className="voice-notice" role="status">
          {notReady && !active ? "The terminal is not ready for input." : snapshot.notice}
        </p>
      ) : null}
      {active || snapshot.results.length ? (
        <VoicePanel controller={controller} canInsert={(result) => result.terminalId === terminalId} insert={props.insert} onAction={onControlAction} />
      ) : null}
    </div>
  );
}

function PrimaryButton({ controller, availability, ready, snapshot, start, onControlAction }: Props & { snapshot: VoiceSnapshot; start: () => void }) {
  const elapsed = useElapsed(snapshot.phase === "recording" ? snapshot.startedAt : 0);
  const primary = {
    recording: { label: `Stop ${elapsed}`, title: "Stop and transcribe", action: () => controller.stop(), disabled: false },
    permission: { label: "Cancel", title: "Cancel voice input", action: () => controller.cancel(), disabled: false },
    transcribing: { label: "Transcribing…", title: "Transcribing", action: () => {}, disabled: true },
  }[snapshot.phase as "recording" | "permission" | "transcribing"] ?? {
    label: "Voice",
    title: availability.enabled ? "Dictate into this terminal" : availability.reason,
    action: start,
    disabled: !availability.enabled || !ready || snapshot.hasDraft,
  };
  return <VoiceButton label={primary.label} title={primary.title} disabled={primary.disabled}
    recording={snapshot.phase === "recording"} results={snapshot.results.length} onClick={() => {
      primary.action();
      onControlAction();
    }} />;
}

function VoiceButton({ label, title, disabled, recording, results, onClick }: {
  label: string; title: string; disabled: boolean; recording?: boolean; results?: number; onClick?: () => void;
}) {
  const state = recording ? "voice-recording" : undefined;
  return <button type="button" className={["terminal-header-action", state].filter(Boolean).join(" ")}
    disabled={disabled} aria-label={title} title={title} onClick={onClick}>
    <MicrophoneIcon /><span>{label}</span>{results ? <b>{results}</b> : null}
  </button>;
}
