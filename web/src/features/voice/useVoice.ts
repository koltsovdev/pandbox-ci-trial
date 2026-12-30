import { useEffect, useState, useSyncExternalStore } from "react";
import type { VoiceController } from "./voiceController";
import type { VoiceSnapshot } from "./voiceTypes";

export const RECORDING_WARNING_SECONDS = 30;

const noVoiceSnapshot = () => undefined;
const noVoiceSubscription = () => () => {};

export function useVoiceSnapshot(controller: VoiceController): VoiceSnapshot;
export function useVoiceSnapshot(controller?: VoiceController): VoiceSnapshot | undefined;
export function useVoiceSnapshot(controller?: VoiceController) {
  return useSyncExternalStore(controller?.subscribe ?? noVoiceSubscription, controller?.getSnapshot ?? noVoiceSnapshot);
}

function elapsedLabel(milliseconds: number) {
  const seconds = Math.max(0, Math.floor(milliseconds / 1000));
  return `${Math.floor(seconds / 60)}:${String(seconds % 60).padStart(2, "0")}`;
}

/** Wall-clock recording time as m:ss, independent of recorder chunks. */
export function useRecordingTime(snapshot?: VoiceSnapshot) {
  const startedAt = snapshot?.phase === "recording" ? snapshot.startedAt : 0;
  const [now, setNow] = useState(() => Date.now());
  useEffect(() => {
    if (!startedAt) return;
    setNow(Date.now());
    const timer = window.setInterval(() => setNow(Date.now()), 500);
    return () => window.clearInterval(timer);
  }, [startedAt]);
  const limit = snapshot?.maxMs ?? 0;
  const elapsed = startedAt ? Math.min(limit, Math.max(0, now - startedAt)) : 0;
  const remaining = limit - elapsed;
  return {
    elapsed: elapsedLabel(elapsed),
    limit: elapsedLabel(limit),
    fraction: limit ? elapsed / limit : 0,
    ending: !!startedAt && remaining <= RECORDING_WARNING_SECONDS * 1000,
    left: elapsedLabel(Math.ceil(remaining / 1000) * 1000),
  };
}

/** A short status message that clears itself. */
export function useTransientFlag(milliseconds: number) {
  const [flag, setFlag] = useState(false);
  useEffect(() => {
    if (!flag) return;
    const timer = window.setTimeout(() => setFlag(false), milliseconds);
    return () => window.clearTimeout(timer);
  }, [flag, milliseconds]);
  return [flag, setFlag] as const;
}
