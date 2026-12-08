import { describe, expect, it } from "vitest";
import { recordingFileName, voiceAvailability } from "./voiceSupport";

describe("voice availability", () => {
  const recorder = (supported: string[]) => ({ isTypeSupported: (type: string) => supported.includes(type) });
  const media = { getUserMedia: () => undefined };
  it("explains why the Voice button is inactive", () => {
    expect(voiceAvailability(false, { isSecureContext: true, mediaDevices: media, MediaRecorder: recorder(["audio/mp4"]) }).reason).toBe("Connect OpenAI in Settings to use voice input");
    expect(voiceAvailability(true, { isSecureContext: false, mediaDevices: media, MediaRecorder: recorder(["audio/mp4"]) }).reason).toBe("Voice input needs HTTPS");
    expect(voiceAvailability(true, { isSecureContext: true, mediaDevices: media }).reason).toBe("This browser cannot record audio");
    expect(voiceAvailability(true, { isSecureContext: true, MediaRecorder: recorder(["audio/mp4"]) }).reason).toBe("This browser cannot record audio");
    expect(voiceAvailability(true, { isSecureContext: true, mediaDevices: media, MediaRecorder: recorder(["audio/ogg"]) }).reason).toBe("This browser cannot record audio");
  });
  it("prefers WebM/Opus and falls back to MP4 by feature detection", () => {
    expect(voiceAvailability(true, { isSecureContext: true, mediaDevices: media, MediaRecorder: recorder(["audio/mp4", "audio/webm;codecs=opus"]) })).toMatchObject({ enabled: true, mimeType: "audio/webm;codecs=opus" });
    expect(voiceAvailability(true, { isSecureContext: true, mediaDevices: media, MediaRecorder: recorder(["audio/mp4"]) })).toMatchObject({ enabled: true, mimeType: "audio/mp4" });
    expect(recordingFileName("audio/mp4")).toBe("voice.mp4");
    expect(recordingFileName("audio/webm;codecs=opus")).toBe("voice.webm");
  });
});
