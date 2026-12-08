import { Buffer } from 'node:buffer';

export const MAX_FRAME_BYTES = 1024 * 1024;

export function frameByteLength(message) {
  return Buffer.byteLength(JSON.stringify(message)) + 4;
}

export function encodeFrame(message) {
  const body = Buffer.from(JSON.stringify(message));
  if (body.length === 0 || body.length > MAX_FRAME_BYTES) throw Object.assign(new Error('runtime frame exceeds limit'), { code: 'frame_too_large' });
  const result = Buffer.allocUnsafe(body.length + 4);
  result.writeUInt32BE(body.length, 0);
  body.copy(result, 4);
  return result;
}

export function decodeFrames(onMessage, onError) {
  let buffered = Buffer.alloc(0);
  let paused = false;
  const drain = () => {
    try {
      while (!paused && buffered.length >= 4) {
        const length = buffered.readUInt32BE(0);
        if (length === 0 || length > MAX_FRAME_BYTES) throw new Error('invalid runtime frame length');
        if (buffered.length < length + 4) return;
        const body = buffered.subarray(4, length + 4);
        buffered = buffered.subarray(length + 4);
        const message = JSON.parse(body.toString('utf8'));
        if (!message || typeof message !== 'object' || Array.isArray(message)) throw new Error('runtime frame must be an object');
        if (onMessage(message, length + 4) === false) paused = true;
      }
    } catch (error) {
      buffered = Buffer.alloc(0);
      onError(error);
    }
  };
  const receive = chunk => {
    buffered = Buffer.concat([buffered, chunk]);
    drain();
  };
  receive.resume = () => {
    paused = false;
    drain();
    return !paused;
  };
  receive.bufferedBytes = () => buffered.length;
  receive.paused = () => paused;
  return receive;
}
