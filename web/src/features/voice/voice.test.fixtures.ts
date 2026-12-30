import { act } from "@testing-library/react";
import { vi } from "vitest";
import { VoiceController, type VoiceTarget } from "./voiceController";
import type { VoiceDependencies } from "./voiceTypes";

export class FakeTrack {
  stopped = false;
  stop() { this.stopped = true; }
}
export function fakeStream() {
  const tracks = [new FakeTrack()];
  return { stream: { getTracks: () => tracks } as unknown as MediaStream, tracks };
}
export class FakeRecorder {
  state: "inactive" | "recording" = "inactive";
  mimeType = "audio/webm;codecs=opus";
  ondataavailable: ((event: { data: Blob }) => void) | null = null;
  onstop: (() => void) | null = null;
  start() { this.state = "recording"; }
  emit(bytes: number) { this.ondataavailable?.({ data: new Blob([new Uint8Array(bytes)]) }); }
  stop() {
    if (this.state === "inactive") return;
    this.state = "inactive";
    // Browsers deliver the final chunk before the stop event.
    queueMicrotask(() => { this.emit(4); this.onstop?.(); });
  }
}

export function harness(options: {
  transcribe?: (audio: Blob) => Promise<{ text: string }>;
  startFails?: boolean;
  maxSeconds?: VoiceDependencies["maxSeconds"];
  openLevel?: VoiceDependencies["openLevel"];
  drafts?: VoiceDependencies["drafts"];
} = {}) {
  const recorders: FakeRecorder[] = [];
  const streams: FakeTrack[][] = [];
  let grant: (stream: MediaStream) => void = () => {};
  let deny: (reason: unknown) => void = () => {};
  const getUserMedia = vi.fn(() => new Promise<MediaStream>((resolve, reject) => { grant = resolve; deny = reject; }));
  const transcribe = vi.fn((audio: Blob, _name: string, _signal: AbortSignal, _recordingMs?: number) => (options.transcribe ?? (async () => ({ text: "hello\nworld" })))(audio));
  const controller = new VoiceController({
    owner: "test-owner",
    getUserMedia,
    createRecorder: () => {
      const recorder = new FakeRecorder();
      if (options.startFails) recorder.start = () => { throw new DOMException("inactive stream", "NotSupportedError"); };
      recorders.push(recorder);
      return recorder as unknown as MediaRecorder;
    },
    openLevel: options.openLevel,
    drafts: options.drafts,
    transcribe,
    maxSeconds: options.maxSeconds,
  });
  const pasted: string[] = [];
  let pasteAllowed = true;
  let holds = 0;
  const target: VoiceTarget = {
    terminalId: "tab-codex",
    resource: { id: "tab-codex" },
    paste: (text) => { if (!pasteAllowed) return false; pasted.push(text); return true; },
    holdFocus: () => { holds++; return () => { holds--; }; },
  };
  return {
    controller, getUserMedia, transcribe, recorders, streams, pasted, target,
    holds: () => holds,
    blockPaste: () => { pasteAllowed = false; },
    grant: () => { const { stream, tracks } = fakeStream(); streams.push(tracks); grant(stream); },
    deny: (name: string) => deny(new DOMException("denied", name)),
    flush: () => act(async () => { for (let i = 0; i < 5; i++) await Promise.resolve(); }),
  };
}
