import { APIError } from "../../httpError";
import { openVoiceLevel } from "./voiceLevel";
import { MAX_RECORDING_MS, stopTracks, VoiceRecording } from "./voiceRecording";
import { SnapshotStore } from "../../snapshotStore";
import { voiceDrafts, type VoiceDraft } from "./voiceDrafts";
import { recordingFileName } from "./voiceSupport";
import { terminalSafeTranscript } from "./voiceText";
import type { VoiceDependencies, VoiceResult, VoiceSnapshot, VoiceTarget } from "./voiceTypes";

export { MAX_RECORDING_BYTES, MAX_RECORDING_MS } from "./voiceRecording";
export type { VoiceResult, VoiceSnapshot, VoiceTarget } from "./voiceTypes";

export const NOTICE_MS = 4000;
const LIMIT_NOTICE_MS = 15_000;
const INSERTED = "Inserted. Review it, then press Enter to send.";
const INSERTED_IN_DRAFT = "Inserted into the draft. Review it before sending.";
const LIMIT_TRANSCRIBING = "Recording limit reached. Transcribing…";
const LIMIT_INSERTED = "Recording limit reached. Text added. Record again to continue.";
const UNSENT = "Unsent recording";
const MEMORY_ONLY = "The browser could not save the recording. Download it before closing this tab.";
const SUSPENDED = "Voice input stopped because Pandbox asked you to verify your identity. Try again.";

type PendingRecording = VoiceDraft & {
  saved: Promise<boolean>;
  checkpoint?: Promise<boolean>;
  unlock?: () => void;
  target?: VoiceTarget;
  limitReached?: boolean;
};

/** Voice state shared by the workspace's terminal and conversation views. */
export class VoiceController extends SnapshotStore<VoiceSnapshot> {
  private recording: VoiceRecording | null = null;
  private draft?: PendingRecording;
  private upload?: AbortController;
  private restoreVersion = 0;
  private restoring = Promise.resolve();
  private stopMessage = "";
  private escapeListening = false;
  private noticeTimer = 0;

  constructor(private readonly dependencies: VoiceDependencies) {
    super({ phase: "idle", startedAt: 0, maxMs: MAX_RECORDING_MS, message: "", notice: "", results: [], controls: 0, hasDraft: false });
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
    if (this.recording || this.draft) return;
    this.stopMessage = "";
    window.clearTimeout(this.noticeTimer);
    const level = this.dependencies.openLevel?.();
    const recording = new VoiceRecording(target, mimeType, this.dependencies, level);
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
    return this.recording?.target ?? this.draft?.target;
  }

  cancel(message = "") {
    if (this.recording && this.getSnapshot().phase === "transcribing") {
      // Stop was already pressed. Keep the final data from the recorder.
      this.stopMessage = message || "Transcription canceled.";
      return;
    }
    this.upload?.abort();
    this.upload = undefined;
    if (this.recording) {
      if (message) this.recording.saveProgress();
      else this.recording.discard();
      this.finish(this.recording);
    }
    this.update({ phase: this.draft || message ? "error" : "idle",
      message: this.draft ? message || "Transcription canceled." : message, startedAt: 0 });
  }

  /** Stop voice while access is suspended. The recording remains recoverable. */
  suspend() {
    this.restoreVersion++;
    if (this.draft) this.draft.target = undefined;
    const phase = this.getSnapshot().phase;
    if (phase === "permission" || phase === "recording" || phase === "transcribing") this.cancel(SUSPENDED);
  }

  async restore() {
    const store = this.dependencies.drafts;
    if (this.draft || this.recording || !store) return;
    const version = ++this.restoreVersion;
    const current = () => version === this.restoreVersion && !this.draft && !this.recording;
    // A repeated effect must not compete with this tab's previous lock request.
    this.restoring = this.restoring.then(async () => {
      if (!current()) return;
      const draft = await store.first(this.dependencies.owner);
      if (!draft) return;
      if (!current()) return draft.unlock?.();
      this.draft = { ...draft, saved: Promise.resolve(true) };
      this.update({ phase: "error", message: UNSENT, hasDraft: true });
    }).catch(() => {
      // The microphone remains usable when browser storage is unavailable.
    });
    return this.restoring;
  }

  retry() {
    if (this.draft && !this.upload) void this.transcribeDraft(this.draft);
  }

  download() {
    const audio = this.draft?.audio;
    if (!audio) return;
    const url = URL.createObjectURL(audio);
    const link = document.createElement("a");
    link.href = url;
    link.download = recordingFileName(audio.type);
    link.click();
    window.setTimeout(() => URL.revokeObjectURL(url), 1_000);
  }

  async deleteRecording() {
    const draft = this.draft;
    if (!draft) return;
    try {
      if (await draft.saved || await draft.checkpoint) await this.dependencies.drafts?.remove(draft.id);
    } catch {
      if (this.draft === draft) this.update({ phase: "error", message: "The browser could not delete the recording. Try again." });
      return;
    }
    if (this.draft !== draft) return;
    draft.unlock?.();
    this.draft = undefined;
    this.update({ phase: "idle", message: "", hasDraft: false,
      results: this.getSnapshot().results.filter(result => result.id !== draft.id) });
    void this.restore();
  }

  /** Explicit insert; the caller only offers the original live input. */
  insert(id: string, paste: (text: string) => boolean) {
    const result = this.getSnapshot().results.find((item) => item.id === id);
    if (!result || !paste(result.conversation ? result.text : terminalSafeTranscript(result.text))) return false;
    this.usedResult(id, result.conversation ? INSERTED_IN_DRAFT : INSERTED);
    return true;
  }

  usedResult(id: string, notice?: string) {
    if (this.draft?.id === id) void this.deleteRecording();
    else this.dismiss(id);
    if (notice) this.showNotice(notice);
  }

  dismiss(id: string) {
    this.update({ results: this.getSnapshot().results.filter(item => item.id !== id) });
    if (this.draft?.id === id) this.update({ phase: "error", message: UNSENT });
  }

  dispose() {
    this.restoreVersion++;
    if (this.draft?.unlock) void this.draft.saved.then(this.draft.unlock);
    this.draft = undefined;
    if (this.recording) this.finish(this.recording);
    this.cancel();
    window.clearTimeout(this.noticeTimer);
    this.update({ results: [], notice: "", hasDraft: false });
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
      recording.begin(stream, {
        onLimit: () => {
          if (this.recording !== recording || this.getSnapshot().phase !== "recording") return;
          recording.limitReached = true;
          this.stop();
        },
        onStopped: () => void this.transcribe(recording),
      });
    } catch {
      return this.fail(recording, "This browser could not start recording. Try again.");
    }
    this.update({ phase: "recording", startedAt: Date.now(), maxMs: recording.maxMs });
  }

  private permissionFailed(recording: VoiceRecording, reason: unknown) {
    if (recording !== this.recording) return;
    this.fail(recording, permissionMessage(reason));
  }

  private beginTranscribing(recording: VoiceRecording) {
    recording.stopCapture();
    this.listenForEscape(false);
    if (this.getSnapshot().phase !== "transcribing") this.update({ phase: "transcribing", message: recording.limitReached ? LIMIT_TRANSCRIBING : "" });
  }

  // Runs after the recorder's final dataavailable and its stop event.
  private async transcribe(recording: VoiceRecording) {
    if (recording !== this.recording) return;
    const completed = recording.complete();
    if (!completed) return this.fail(recording, "Nothing was recorded. Check the microphone and try again.");
    const draft = { ...completed, target: this.stopMessage ? undefined : recording.target };
    this.draft = draft;
    this.finish(recording);
    this.update({ hasDraft: true, startedAt: 0 });
    if (!this.stopMessage) return this.transcribeDraft(draft, recording.sendTranscript);
    await this.recordingError(draft, this.stopMessage);
  }

  private async transcribeDraft(draft: PendingRecording, send?: VoiceRecording["sendTranscript"]) {
    const upload = this.upload = new AbortController();
    this.update({ phase: "transcribing", message: draft.limitReached ? LIMIT_TRANSCRIBING : "", startedAt: 0 });
    const current = () => this.upload === upload && this.draft === draft;
    try {
      if (this.dependencies.drafts) await draft.saved;
      if (!current()) return;
      const { audio } = draft;
      const { text } = await this.dependencies.transcribe(audio, recordingFileName(audio.type), upload.signal, draft.recordingMs);
      if (!current()) return;
      const input = draft.conversation ? text ?? "" : terminalSafeTranscript(text ?? "");
      if (!input.trim()) return await this.recordingError(draft, "No speech was recognized.");
      const target = draft.target;
      const { id } = draft;
      if (send?.(input, () => this.usedResult(id))) {
        draft.target = undefined;
        this.update({ phase: "idle" });
        return;
      }
      if (target?.paste(input)) {
        await this.deleteRecording();
        this.showNotice(draft.limitReached ? LIMIT_INSERTED : draft.conversation ? INSERTED_IN_DRAFT : INSERTED);
        return;
      }
      const result: VoiceResult = { id: draft.id, terminalId: target?.terminalId ?? "", resource: target?.resource,
        text, conversation: draft.conversation };
      this.update({ phase: "idle", results: [result] });
    } catch (reason) {
      if (current()) await this.recordingError(draft, transcriptionMessage(reason));
    } finally {
      if (this.upload === upload) this.upload = undefined;
    }
  }

  private async recordingError(draft: PendingRecording, message: string) {
    if (this.dependencies.drafts && !(await draft.saved)) message += ` ${MEMORY_ONLY}`;
    if (this.draft === draft) this.update({ phase: "error", message, startedAt: 0 });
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
    const duration = notice === LIMIT_INSERTED ? LIMIT_NOTICE_MS : NOTICE_MS;
    this.noticeTimer = window.setTimeout(() => this.update({ notice: "" }), duration);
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

export function browserVoiceDependencies(
  owner: string,
  transcribe: VoiceDependencies["transcribe"],
  maxSeconds: VoiceDependencies["maxSeconds"],
): VoiceDependencies {
  return {
    owner,
    getUserMedia: (constraints) => navigator.mediaDevices.getUserMedia(constraints),
    maxSeconds,
    createRecorder: (stream, mimeType) => new MediaRecorder(stream, { mimeType, audioBitsPerSecond: 32_000 }),
    openLevel: openVoiceLevel,
    drafts: voiceDrafts,
    transcribe,
  };
}
