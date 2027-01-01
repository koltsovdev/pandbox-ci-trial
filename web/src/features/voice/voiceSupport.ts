// Recording formats in preference order. The browser decides through
// MediaRecorder.isTypeSupported; there is no user-agent branching and no
// audio conversion.
export const RECORDING_TYPES = ["audio/webm;codecs=opus", "audio/mp4"] as const;

export const VOICE_PRIVACY_NOTE = "Audio is sent to OpenAI with your API key.";

export type VoiceAvailability =
  | { enabled: true; mimeType: string; reason: "" }
  | { enabled: false; mimeType: ""; reason: string; needsSetup?: true };

type Environment = {
  isSecureContext: boolean;
  mediaDevices?: { getUserMedia?: unknown };
  MediaRecorder?: { isTypeSupported?: (type: string) => boolean };
};

function browserEnvironment(): Environment {
  return {
    isSecureContext: window.isSecureContext,
    mediaDevices: navigator.mediaDevices,
    MediaRecorder: (globalThis as { MediaRecorder?: Environment["MediaRecorder"] })
      .MediaRecorder,
  };
}

export function voiceAvailability(
  openaiConnected: boolean,
  environment: Environment = browserEnvironment(),
): VoiceAvailability {
  // Without a key the button stays inactive and never asks for the microphone.
  if (!openaiConnected)
    return { enabled: false, mimeType: "", reason: "Connect OpenAI in Settings to use voice input", needsSetup: true };
  if (!environment.isSecureContext)
    return { enabled: false, mimeType: "", reason: "Voice input needs HTTPS" };
  const supported = environment.MediaRecorder?.isTypeSupported;
  const mimeType =
    typeof environment.mediaDevices?.getUserMedia === "function" && typeof supported === "function"
      ? RECORDING_TYPES.find((type) => supported.call(environment.MediaRecorder, type))
      : undefined;
  if (!mimeType)
    return { enabled: false, mimeType: "", reason: "This browser cannot record audio" };
  return { enabled: true, mimeType, reason: "" };
}

export function recordingFileName(mimeType: string): string {
  return mimeType.startsWith("audio/mp4") ? "voice.mp4" : "voice.webm";
}
