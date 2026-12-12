import type { VoiceDependencies, VoiceTarget } from "./voiceTypes";
import type { VoiceLevel } from "./voiceLevel";

export const MAX_RECORDING_MS = 5 * 60_000;
// Below OpenAI's 25 MB limit with room for the multipart framing.
export const MAX_RECORDING_BYTES = 24_000_000;
const CHUNK_MS = 1000;

type RecordingEvents = { onLimit: () => void; onStopped: () => void };

export function stopTracks(stream?: MediaStream) {
  stream?.getTracks().forEach((track) => track.stop());
}

/**
 * Owns every resource of one recording: the focus hold, microphone tracks,
 * recorder, chunks, limit timer and upload cancellation. release() frees
 * all of them and is safe at any point, including after a failed start.
 */
export class VoiceRecording {
  stream?: MediaStream;
  recorder?: MediaRecorder;
  abort?: AbortController;
  sendTranscript?: (text: string) => boolean;
  private chunks: Blob[] = [];
  private bytes = 0;
  private timer = 0;
  private releaseFocus?: () => void;

  constructor(
    readonly target: VoiceTarget,
    readonly mimeType: string,
    private level?: VoiceLevel,
  ) {
    this.releaseFocus = target.holdFocus();
  }

  focusReturned() {
    this.releaseFocus?.();
    this.releaseFocus = undefined;
  }

  /** Throws when the recorder cannot be created or started. */
  begin(stream: MediaStream, create: VoiceDependencies["createRecorder"], events: RecordingEvents) {
    this.stream = stream;
    this.recorder = create(stream, this.mimeType);
    this.recorder.ondataavailable = (event) => this.collect(event.data, events.onLimit);
    this.recorder.onstop = events.onStopped;
    this.recorder.start(CHUNK_MS);
    this.level?.attach(stream);
    this.timer = window.setTimeout(events.onLimit, MAX_RECORDING_MS);
  }

  readLevel() {
    return this.level?.read() ?? 0;
  }

  stopCapture() {
    window.clearTimeout(this.timer);
    this.level?.close();
    this.level = undefined;
  }

  /** The recorded audio with the recorder's actual type; chunks are dropped. */
  takeAudio() {
    const audio = new Blob(this.chunks, { type: this.recorder?.mimeType || this.mimeType });
    this.chunks = [];
    return audio;
  }

  release() {
    this.stopCapture();
    this.focusReturned();
    this.abort?.abort();
    this.detachRecorder();
    stopTracks(this.stream);
    this.chunks = [];
  }

  private collect(data: Blob, onLimit: () => void) {
    if (!data.size) return;
    this.chunks.push(data);
    this.bytes += data.size;
    if (this.bytes >= MAX_RECORDING_BYTES) onLimit();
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
