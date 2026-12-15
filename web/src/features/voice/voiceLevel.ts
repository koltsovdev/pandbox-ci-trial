export type VoiceLevel = { attach: (stream: MediaStream) => void; read: () => number; close: () => void };

const fftSize = 512;
const waveformGain = 3;

/** Sample the recorder's stream without playing it back or opening another microphone. */
export function openVoiceLevel(): VoiceLevel | undefined {
  if (typeof AudioContext === "undefined") return;
  let context: AudioContext | undefined;
  let source: MediaStreamAudioSourceNode | undefined;
  let analyser: AnalyserNode | undefined;
  let closed = false;
  const close = () => {
    if (closed) return;
    closed = true;
    source?.disconnect();
    analyser?.disconnect();
    if (context && context.state !== "closed") void context.close().catch(() => {});
  };
  try {
    // Create and resume during the mic click, before asynchronous permission.
    context = new AudioContext();
    const audio = context;
    const meter = analyser = context.createAnalyser();
    meter.fftSize = fftSize;
    if (audio.state !== "running") void audio.resume().catch(close);
    const samples = new Float32Array(meter.fftSize);
    return {
      attach: stream => {
        if (closed) return;
        try {
          source = audio.createMediaStreamSource(stream);
          source.connect(meter);
        } catch {
          close();
        }
      },
      read: () => {
        if (audio.state !== "running") return 0;
        meter.getFloatTimeDomainData(samples);
        let power = 0;
        for (const sample of samples) power += sample * sample;
        return Math.min(1, Math.sqrt(power / samples.length) * waveformGain);
      },
      close,
    };
  } catch {
    close();
    // Recording remains available if Web Audio is unavailable.
  }
}
