import { IconArrowUp, IconSquareFilled } from "@tabler/icons-react";
import { useEffect, useRef, useState, type CSSProperties, type Ref } from "react";
import { CloseIcon, MicrophoneIcon } from "../../WorkspaceIcons";
import { Button } from "../../ui/Button";
import { OptionsPopover } from "../../ui/OptionsPopover";
import { Tooltip } from "../../ui/Tooltip";
import { workspaceRoutePath } from "../../workspaceNavigation";
import { RECORDING_WARNING_SECONDS, useRecordingTime, useTransientFlag, useVoiceSnapshot } from "../voice/useVoice";
import { VoicePanel, VoiceRecoveryActions } from "../voice/VoicePanel";
import { NOTICE_MS, type VoiceController } from "../voice/voiceController";
import type { VoiceAvailability } from "../voice/voiceSupport";
import type { VoiceResult, VoiceTarget } from "../voice/voiceTypes";

export type ComposerVoiceControls = {
  controller: VoiceController;
  availability: VoiceAvailability;
  openIntegrations?: () => void;
  capture: () => VoiceTarget | null;
  /** Without it a transcript can only be added to the draft. */
  pinSend?: VoiceTarget["pinSend"];
  canInsert: (result: VoiceResult) => boolean;
  insert: (result: VoiceResult) => (text: string) => boolean;
};

const phaseAnnouncements = {
  permission: "Allow microphone access",
  recording: "Recording",
  transcribing: "Transcribing",
};

export function useComposerVoice(controls: ComposerVoiceControls | undefined, focusInput: () => void) {
  const controller = controls?.controller;
  const snapshot = useVoiceSnapshot(controller);
  const [notReady, setNotReady] = useTransientFlag(NOTICE_MS);
  const [recoveryOpen, setRecoveryOpen] = useState(false);
  const [disabledReasonOpen, setDisabledReasonOpen] = useState<boolean>();
  const recoveryButton = useRef<HTMLButtonElement>(null);
  const cancelButton = useRef<HTMLButtonElement>(null);
  useEffect(() => controller?.attachControl(), [controller]);

  const phase = snapshot?.phase;
  const active = phase === "permission" || phase === "recording" || phase === "transcribing";
  const time = useRecordingTime(snapshot);
  const limitMessage = phase === "transcribing" ? snapshot?.message : "";
  const announcement = time.ending ? `${RECORDING_WARNING_SECONDS} seconds left.` : limitMessage || (active ? phaseAnnouncements[phase] : "");
  const error = snapshot?.phase === "error" && controller ? <div className="composer-voice-error">
    <small role="alert">{snapshot.message}</small>
    {snapshot.hasDraft ? <VoiceRecoveryActions controller={controller} act={action => () => { action(); focusInput(); }} />
      : <Button appearance="compact" variant="link" onClick={() => { controller.cancel(); focusInput(); }}>Dismiss</Button>}
  </div> : null;
  const availability = controls?.availability;
  const needsSetup = availability?.enabled === false && availability.needsSetup;
  const openIntegrations = controls?.openIntegrations;
  const status = error || (notReady ? <small className="composer-voice-error" role="alert">This session is not ready for input.</small>
    : snapshot?.notice ? <small className="composer-voice-notice" role="status">{snapshot.notice}</small> : null);

  if (!controller || !controls || !snapshot || !availability) return { active, phase, announcement, cancelButton, status };
  const mic = <Button appearance="icon" touchTarget aria-label={availability.enabled ? "Click to record" : "Microphone"}
    disabled={!availability.enabled || snapshot.hasDraft} onClick={() => {
      const target = controls.capture();
      setNotReady(!target);
      if (target && availability.enabled) controller.start(target, availability.mimeType);
    }}><MicrophoneIcon /></Button>;
  const microphone = needsSetup ? <OptionsPopover label="OpenAI voice input setup" panelClassName="composer-voice-setup"
    trigger={{ appearance: "icon", touchTarget: true, "aria-label": "Set up OpenAI voice input", children: <MicrophoneIcon /> }}>
    <span>Set up the OpenAI integration first.</span>
    <a href={workspaceRoutePath({ kind: "settings", section: "integrations" })} onClick={event => {
      if (!openIntegrations || event.button !== 0 || event.ctrlKey || event.metaKey || event.shiftKey || event.altKey) return;
      event.preventDefault();
      openIntegrations();
    }}>Open integration settings</a>
  </OptionsPopover> : <Tooltip label={availability.enabled ? "Click to record" : "Voice input unavailable"} variant="action"
    description={availability.enabled ? "Transcribes into the draft" : availability.reason}
    opened={availability.enabled ? undefined : disabledReasonOpen}>
    {availability.enabled ? mic : <span className="composer-voice-disabled" tabIndex={0}
      onClick={event => {
        event.currentTarget.focus({ preventScroll: true });
        setDisabledReasonOpen(open => open !== true);
      }}
      onBlur={() => setDisabledReasonOpen(undefined)}
      onKeyDown={event => {
        if (event.key === "Escape") setDisabledReasonOpen(false);
      }}
      role="group" aria-label="Voice input unavailable">{mic}</span>}
  </Tooltip>;

  const target = controller.recordingTarget;
  // A composer mounted after a session switch has a different send callback.
  const field = active ? <RecordingField controller={controller} phase={phase}
    cancelRef={cancelButton} time={time} limitMessage={limitMessage}
    waveform={target?.conversation === true} canSend={controls.pinSend !== undefined && target?.pinSend === controls.pinSend} /> : null;

  const recovery = !active && snapshot.results.length > 0 ? <div className="voice-control"
    onKeyDown={event => {
      if (event.key !== "Escape" || !recoveryOpen) return;
      event.preventDefault();
      event.stopPropagation();
      setRecoveryOpen(false);
      recoveryButton.current?.focus();
    }}>
    <Button appearance="compact" variant="secondary" ref={recoveryButton} aria-expanded={recoveryOpen}
      onClick={() => setRecoveryOpen(open => !open)}>Voice results</Button>
    {recoveryOpen && <VoicePanel controller={controller} resultsOnly canInsert={controls.canInsert} insert={controls.insert}
      onAction={focusInput} />}
  </div> : null;
  return { active, phase, announcement, cancelButton, status, microphone, field, recovery };
}

function RecordingField({ controller, phase, cancelRef, waveform, canSend, time, limitMessage }: {
  time: ReturnType<typeof useRecordingTime>;
  limitMessage?: string;
  controller: VoiceController;
  phase: "permission" | "recording" | "transcribing";
  cancelRef: Ref<HTMLButtonElement>;
  waveform: boolean;
  canSend: boolean;
}) {
  const recording = phase === "recording";
  return <div className="conversation-composer-row composer-voice-state" data-phase={phase} data-ending={time.ending || undefined}>
    <Tooltip label="Cancel" variant="action">
      <Button className="composer-voice-cancel" appearance="icon" touchTarget ref={cancelRef} aria-label="Cancel"
        onClick={() => controller.cancel()}><CloseIcon /></Button>
    </Tooltip>
    {recording && <>
      <span className="composer-voice-clock" role="timer">
        <i />{time.ending ? <b>{time.left} left</b> : <><b>{time.elapsed}</b><span> / {time.limit}</span></>}
      </span>
      <span className="composer-voice-progress" aria-hidden="true"><i style={{ width: `${time.fraction * 100}%` }} /></span>
    </>}
    {limitMessage && <span className="composer-voice-limit" aria-hidden="true">{limitMessage}</span>}
    {phase === "permission" ? <span aria-hidden="true">{phaseAnnouncements.permission}</span>
      : recording && !waveform ? <span className="composer-voice-wave" aria-hidden="true" />
      : <VoiceWaveform controller={recording ? controller : undefined} />}
    {recording && <Tooltip label="Transcribe" variant="action" description="Add the transcript to the draft">
      <Button className="composer-voice-action" appearance="dialog" touchTarget aria-label="Transcribe" onClick={() => controller.stop()}>
        <IconSquareFilled size={16} aria-hidden="true" /><span>Transcribe</span>
      </Button>
    </Tooltip>}
    {recording && canSend && <Tooltip label="Transcribe & Send" variant="action" description="Send the transcript with the draft">
      <Button className="composer-voice-action" appearance="dialog" variant="secondary" touchTarget
        aria-label="Transcribe & Send" onClick={() => controller.stop("send")}>
        <IconArrowUp size={21} aria-hidden="true" /><span>Transcribe &amp; Send</span>
      </Button>
    </Tooltip>}
  </div>;
}

const sampleIntervalMs = 55;
const waveformFloor = 0.12;
const processingSpreadMs = 800;

function VoiceWaveform({ controller }: { controller?: VoiceController }) {
  const wave = useRef<HTMLDivElement>(null);
  const [barCount, setBarCount] = useState(1);
  useEffect(() => {
    const element = wave.current;
    if (!element) return;
    const fit = () => setBarCount(Math.max(1, Math.round(element.clientWidth / 6)));
    fit();
    if (typeof ResizeObserver === "undefined") return;
    const observer = new ResizeObserver(fit);
    observer.observe(element);
    return () => observer.disconnect();
  }, []);
  useEffect(() => {
    if (!controller) return;
    const bars = Array.from(wave.current?.children ?? []) as HTMLSpanElement[];
    const levels = new Float32Array(bars.length).fill(waveformFloor);
    const reduced = window.matchMedia("(prefers-reduced-motion: reduce)");
    let timer: number | undefined;
    const update = () => {
      levels.copyWithin(0, 1);
      levels[levels.length - 1] = Math.max(waveformFloor, controller.readLevel());
      bars.forEach((bar, index) => { bar.style.setProperty("--voice-bar-level", String(levels[index])); });
    };
    const start = () => {
      window.clearInterval(timer);
      if (!reduced.matches) timer = window.setInterval(update, sampleIntervalMs);
    };
    start();
    reduced.addEventListener("change", start);
    return () => {
      window.clearInterval(timer);
      reduced.removeEventListener("change", start);
    };
  }, [barCount, controller]);
  return <div className="composer-voice-wave" ref={wave} aria-hidden="true" data-processing={!controller || undefined}
    style={{ "--voice-wave-floor": waveformFloor } as CSSProperties}>
    {Array.from({ length: barCount }, (_, index) => <span key={index}
      style={controller ? undefined : { animationDelay: `${index * processingSpreadMs / barCount}ms` }} />)}
  </div>;
}
