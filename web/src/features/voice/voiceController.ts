import { APIError } from "../../httpError";
import { newIdentity } from "../../identity";
import { openVoiceLevel } from "./voiceLevel";
import { stopTracks, VoiceRecording } from "./voiceRecording";
import { SnapshotStore } from "../../snapshotStore";
import { recordingFileName } from "./voiceSupport";
import { terminalSafeTranscript } from "./voiceText";
import type { VoiceDependencies, VoiceResult, VoiceSnapshot, VoiceTarget } from "./voiceTypes";

export { MAX_RECORDING_BYTES, MAX_RECORDING_MS } from "./voiceRecording";
export type { VoiceResult, VoiceSnapshot, VoiceTarget } from "./voiceTypes";

const MAX_RESULTS = 3;
export const NOTICE_MS = 4000;
const INSERTED = "Inserted. Review it, then press Enter to send.";
const INSERTED_IN_DRAFT = "Inserted into the draft. Review it before sending.";
const SUSPENDED = "Voice input stopped because Pandbox asked you to verify your identity. Try again.";

/**
 * The voice state above the keyed Terminal: at most one recording and a
 * bounded list of transcripts, in memory only.
 */
export class VoiceController extends SnapshotStore<VoiceSnapshot> {
  private recording: VoiceRecording | null = null;
  private escapeListening = false;
  private noticeTimer = 0;

  constructor(private readonly dependencies: VoiceDependencies) {
    super({ phase: "idle", startedAt: 0, message: "", notice: "", results: [], controls: 0 });
  }

  /** Each mounted Voice control counts; with none, the app shows a dock. */
  attachControl() {
    this.update({ controls: this.getSnapshot().controls + 1 });
    let attached = true;
    return () => {
      if (!attached) return;
      attached = false;
      this.update({ controls: this.getSnapshot().controls - 1 });
    };
  }

  start(target: VoiceTarget, mimeType: string) {
    if (this.recording) return;
    const level = this.dependencies.openLevel?.();
    const recording = new VoiceRecording(target, mimeType, level);
    this.recording = recording;
    this.listenForEscape(true);
    this.update({ phase: "permission", startedAt: 0, message: "", notice: "" });
    this.requestMicrophone().then(
      (stream) => this.record(recording, stream),
      (reason) => this.permissionFailed(recording, reason),
    );
  }

  stop(delivery: "draft" | "send" = "draft") {
    const recording = this.recording;
    const phase = this.getSnapshot().phase;
    if (!recording || phase === "permission") return this.cancel();
    if (phase !== "recording") return;
    if (delivery === "send") recording.sendTranscript = recording.target.pinSend?.();
    this.beginTranscribing(recording);
    try {
      recording.recorder?.stop();
    } catch {
      void this.transcribe(recording);
    }
  }

  readLevel() {
    return this.recording?.readLevel() ?? 0;
  }

  get recordingTarget(): Pick<VoiceTarget, "conversation" | "pinSend"> | undefined {
    return this.recording?.target;
  }

  /** Stops tracks, timers and chunks; a late result is discarded. */
  cancel() {
    const recording = this.recording;
    this.recording = null;
    recording?.release();
    this.listenForEscape(false);
    this.update({ phase: "idle", message: "", startedAt: 0 });
  }

  /**
   * Pandbox asked the owner to sign in or verify again: the microphone and
   * any upload stop at once. Retained results stay in memory, unseen.
   */
  suspend() {
    const phase = this.getSnapshot().phase;
    if (phase !== "permission" && phase !== "recording" && phase !== "transcribing") return;
    this.cancel();
    this.update({ phase: "error", message: SUSPENDED });
  }

  /** Explicit insert; the caller only offers the original live input. */
  insert(id: string, paste: (text: string) => boolean) {
    const result = this.getSnapshot().results.find((item) => item.id === id);
    if (!result || !paste(result.conversation ? result.text : terminalSafeTranscript(result.text))) return false;
    this.dismiss(id);
    this.showNotice(result.conversation ? INSERTED_IN_DRAFT : INSERTED);
    return true;
  }

  dismiss(id: string) {
    this.update({ results: this.getSnapshot().results.filter((item) => item.id !== id) });
  }

  dispose() {
    this.cancel();
    window.clearTimeout(this.noticeTimer);
    this.update({ results: [], notice: "" });
  }

  private requestMicrophone() {
    try {
      return this.dependencies.getUserMedia({ audio: true });
    } catch (reason) {
      return Promise.reject(reason);
    }
  }

  private record(recording: VoiceRecording, stream: MediaStream) {
    recording.focusReturned();
    // A prompt answered after Cancel: close the stream at once.
    if (recording !== this.recording) return stopTracks(stream);
    try {
      recording.begin(stream, this.dependencies.createRecorder, {
        onLimit: () => this.recording === recording && this.stop(),
        onStopped: () => void this.transcribe(recording),
      });
    } catch {
      return this.fail(recording, "This browser could not start recording. Try again.");
    }
    this.update({ phase: "recording", startedAt: (this.dependencies.now ?? Date.now)() });
  }

  private permissionFailed(recording: VoiceRecording, reason: unknown) {
    if (recording !== this.recording) return;
    this.fail(recording, permissionMessage(reason));
  }

  private beginTranscribing(recording: VoiceRecording) {
    recording.stopCapture();
    this.listenForEscape(false);
    if (this.getSnapshot().phase !== "transcribing") this.update({ phase: "transcribing" });
  }

  // Runs after the recorder's final dataavailable and its stop event.
  private async transcribe(recording: VoiceRecording) {
    if (recording !== this.recording || recording.abort) return;
    this.beginTranscribing(recording);
    stopTracks(recording.stream);
    const audio = recording.takeAudio();
    if (!audio.size) return this.fail(recording, "Nothing was recorded. Check the microphone and try again.");
    recording.abort = new AbortController();
    try {
      const { text } = await this.dependencies.transcribe(audio, recordingFileName(audio.type), recording.abort.signal);
      if (recording === this.recording) this.deliver(recording, text);
    } catch (reason) {
      if (recording === this.recording) this.fail(recording, transcriptionMessage(reason));
    }
  }

  private deliver(recording: VoiceRecording, text: string) {
    this.finish(recording);
    const { terminalId, resource, conversation } = recording.target;
    const input = conversation ? text ?? "" : terminalSafeTranscript(text ?? "");
    if (!input.trim()) return this.update({ phase: "error", message: "No speech was recognized." });
    this.update({ phase: "idle", startedAt: 0 });
    if (recording.sendTranscript?.(input)) return;
    if (recording.target.paste(input)) return this.showNotice(conversation ? INSERTED_IN_DRAFT : INSERTED);
    const result: VoiceResult = { id: newIdentity(), terminalId, resource, text, ...(conversation ? { conversation } : {}) };
    this.update({ results: [result, ...this.getSnapshot().results].slice(0, MAX_RESULTS) });
  }

  private fail(recording: VoiceRecording, message: string) {
    this.finish(recording);
    this.update({ phase: "error", message, startedAt: 0 });
  }

  private finish(recording: VoiceRecording) {
    if (this.recording === recording) this.recording = null;
    recording.release();
    this.listenForEscape(false);
  }

  private showNotice(notice: string) {
    window.clearTimeout(this.noticeTimer);
    this.update({ notice });
    this.noticeTimer = window.setTimeout(() => this.update({ notice: "" }), NOTICE_MS);
  }

  // Escape cancels before xterm sees the key, so it never reaches the agent.
  private onKeyDown = (event: KeyboardEvent) => {
    const phase = this.getSnapshot().phase;
    if (event.key !== "Escape" || (phase !== "permission" && phase !== "recording")) return;
    event.preventDefault();
    event.stopImmediatePropagation();
    this.cancel();
  };

  private listenForEscape(listen: boolean) {
    if (listen === this.escapeListening) return;
    this.escapeListening = listen;
    const events = this.dependencies.events ?? window;
    if (listen) events.addEventListener("keydown", this.onKeyDown as EventListener, true);
    else events.removeEventListener("keydown", this.onKeyDown as EventListener, true);
  }
}

function permissionMessage(reason: unknown) {
  const name = reason instanceof DOMException || reason instanceof Error ? reason.name : "";
  if (name === "NotAllowedError" || name === "SecurityError")
    return "Microphone access was denied. Allow it in the browser's site settings and try again.";
  if (name === "NotFoundError") return "No microphone was found.";
  return "The microphone could not be started.";
}

function transcriptionMessage(reason: unknown) {
  if (reason instanceof APIError && reason.message) return reason.message;
  if (reason instanceof TypeError) return "Pandbox could not be reached. Try again.";
  return "Transcription failed. Try again.";
}

export function browserVoiceDependencies(transcribe: VoiceDependencies["transcribe"]): VoiceDependencies {
  return {
    getUserMedia: (constraints) => navigator.mediaDevices.getUserMedia(constraints),
    createRecorder: (stream, mimeType) => new MediaRecorder(stream, { mimeType }),
    openLevel: openVoiceLevel,
    transcribe,
  };
}
