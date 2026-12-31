import { newIdentity } from "../../identity";
import { holdRecording, type VoiceDraft } from "./voiceDrafts";
import type { VoiceDependencies, VoiceTarget } from "./voiceTypes";
import type { VoiceLevel } from "./voiceLevel";

export const MAX_RECORDING_MS = 5 * 60_000;
// Below OpenAI's 25 MB limit with room for the multipart framing.
export const MAX_RECORDING_BYTES = 24_000_000;
const CHUNK_MS = 1000;
const SAVE_INTERVAL_MS = 10_000;

type RecordingEvents = { onLimit: () => void; onStopped: () => void };

export function stopTracks(stream?: MediaStream) {
  stream?.getTracks().forEach((track) => track.stop());
}

/**
 * Owns every resource of one recording: the focus hold, microphone tracks,
 * recorder, chunks and limit timer. release() frees
 * all of them and is safe at any point, including after a failed start.
 */
export class VoiceRecording {
  stream?: MediaStream;
  recorder?: MediaRecorder;
  sendTranscript?: ReturnType<NonNullable<VoiceTarget["pinSend"]>>;
  private chunks: Blob[] = [];
  private bytes = 0;
  private timer = 0;
  readonly id = newIdentity();
  readonly maxMs: number;
  private started = 0;
  private duration?: number;
  private lastSave = 0;
  private unlock: () => void = () => {};
  private generation?: number;
  private checkpoint?: Promise<boolean>;
  private checkpointBytes = 0;
  private finished?: Promise<unknown>;
  limitReached = false;
  private releaseFocus?: () => void;

  constructor(
    readonly target: VoiceTarget,
    readonly mimeType: string,
    private dependencies: VoiceDependencies,
    private level?: VoiceLevel,
  ) {
    this.releaseFocus = target.holdFocus();
    const seconds = dependencies.maxSeconds?.();
    this.maxMs = seconds && Number.isInteger(seconds) && seconds > 0 ? seconds * 1000 : MAX_RECORDING_MS;
    this.generation = dependencies.drafts?.generation?.();
  }

  focusReturned() {
    this.releaseFocus?.();
    this.releaseFocus = undefined;
  }

  /** Throws when the recorder cannot be created or started. */
  begin(stream: MediaStream, events: RecordingEvents) {
    this.stream = stream;
    this.recorder = this.dependencies.createRecorder(stream, this.mimeType);
    this.recorder.ondataavailable = (event) => this.collect(event.data, events.onLimit);
    this.recorder.onstop = events.onStopped;
    this.recorder.start(CHUNK_MS);
    this.started = performance.now();
    if (this.dependencies.drafts) this.unlock = holdRecording(this.id).unlock;
    this.level?.attach(stream);
    this.timer = window.setTimeout(events.onLimit, this.maxMs);
  }

  readLevel() {
    return this.level?.read() ?? 0;
  }

  stopCapture() {
    this.duration ??= Math.round(performance.now() - this.started);
    window.clearTimeout(this.timer);
    this.level?.close();
    this.level = undefined;
  }

  private draft(): VoiceDraft {
    const audio = new Blob(this.chunks, { type: this.recorder?.mimeType || this.mimeType });
    return { id: this.id, owner: this.dependencies.owner, audio, conversation: this.target.conversation };
  }

  private async save(draft: VoiceDraft) {
    const store = this.dependencies.drafts;
    if (!store || this.generation !== store.generation?.()) return false;
    try {
      await store.save(draft, this.generation);
      return true;
    } catch {
      return false;
    }
  }

  saveProgress() {
    if (!this.dependencies.drafts || this.bytes === this.checkpointBytes) return;
    this.checkpointBytes = this.bytes;
    const previous = this.checkpoint;
    const draft = this.draft();
    // A failed overwrite still leaves the earlier snapshot on disk.
    this.checkpoint = previous
      ? previous.then(async stored => await this.save(draft) || stored)
      : this.save(draft);
  }

  // Only a stopped recorder has a known duration. A partial Blob can lag the clock.
  complete() {
    if (!this.bytes) return;
    this.stopCapture();
    const draft = { ...this.draft(), recordingMs: this.duration || undefined };
    const saved = this.checkpoint ? this.checkpoint.then(() => this.save(draft)) : this.save(draft);
    // Transfer the lock to the pending draft before releasing the microphone.
    const unlock = this.unlock;
    this.unlock = () => {};
    return { ...draft, saved, checkpoint: this.checkpoint, limitReached: this.limitReached, unlock };
  }

  discard() {
    this.finished = this.checkpoint?.then(async stored => {
      if (stored) await this.dependencies.drafts?.remove(this.id);
    });
  }

  release() {
    this.stopCapture();
    this.focusReturned();
    this.detachRecorder();
    stopTracks(this.stream);
    this.chunks = [];
    const writes = this.finished ?? this.checkpoint;
    if (writes) void writes.then(this.unlock, this.unlock);
    else this.unlock();
  }

  private collect(data: Blob, onLimit: () => void) {
    if (!data.size) return;
    this.chunks.push(data);
    this.bytes += data.size;
    if (this.duration !== undefined) return;
    const elapsed = performance.now() - this.started;
    if (this.bytes >= MAX_RECORDING_BYTES || elapsed >= this.maxMs) return onLimit();
    if (elapsed - this.lastSave >= SAVE_INTERVAL_MS) {
      this.lastSave = elapsed;
      this.saveProgress();
    }
  }

  private detachRecorder() {
    const recorder = this.recorder;
    if (!recorder) return;
    recorder.ondataavailable = null;
    recorder.onstop = null;
    if (recorder.state === "inactive") return;
    try {
      recorder.stop();
    } catch {
      /* The tracks are stopped by the caller either way. */
    }
  }
}
