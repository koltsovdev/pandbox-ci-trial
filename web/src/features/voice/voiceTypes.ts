import type { voiceDrafts } from "./voiceDrafts";
import type { VoiceLevel } from "./voiceLevel";

export type VoicePhase =
  | "idle"
  | "permission"
  | "recording"
  | "transcribing"
  | "error";

/**
 * The input captured at Start. Paste goes through the gate of that target.
 */
export type VoiceTarget<Resource = unknown> = {
  terminalId: string;
  resource: Resource;
  conversation?: boolean;
  /** Pastes through the captured gate; false once any revision changed. */
  paste: (text: string) => boolean;
  /** Pins the draft when sending is requested and returns the guarded send action. */
  pinSend?: () => (text: string, onTextUsed: () => void) => boolean;
  /** Keeps the captured gate open while the microphone prompt has focus. */
  holdFocus: () => () => void;
};

/** A transcript that was not inserted automatically. Memory only. */
export type VoiceResult = {
  id: string;
  terminalId: string;
  resource: unknown;
  text: string;
  conversation?: boolean;
};

export type VoiceSnapshot = {
  phase: VoicePhase;
  startedAt: number;
  maxMs: number;
  message: string;
  notice: string;
  results: readonly VoiceResult[];
  controls: number;
  hasDraft: boolean;
};

export type VoiceDependencies = {
  owner: string;
  getUserMedia: (constraints: MediaStreamConstraints) => Promise<MediaStream>;
  createRecorder: (stream: MediaStream, mimeType: string) => MediaRecorder;
  openLevel?: () => VoiceLevel | undefined;
  drafts?: Pick<typeof voiceDrafts, "first" | "save" | "remove"> & { generation?: () => number };
  transcribe: (
    audio: Blob,
    fileName: string,
    signal: AbortSignal,
    recordingMs?: number,
  ) => Promise<{ text: string }>;
  maxSeconds?: () => number | undefined;
  events?: Pick<Window, "addEventListener" | "removeEventListener">;
};
