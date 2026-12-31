import test from 'node:test';
import assert from 'node:assert/strict';
import { decodeFrames, encodeFrame, frameByteLength, MAX_FRAME_BYTES } from '../src/framing.mjs';
import { BoundedWorkQueue } from '../src/bounded-work-queue.mjs';

test('decoder handles split and coalesced frames without losing UTF-8', () => {
  const messages = [];
  const decode = decodeFrames(message => messages.push(message), error => { throw error; });
  const bytes = Buffer.concat([encodeFrame({ text: 'Hello ø 🌍' }), encodeFrame({ value: 2 })]);
  decode(bytes.subarray(0, 3));
  decode(bytes.subarray(3, 11));
  decode(bytes.subarray(11));
  assert.deepEqual(messages, [{ text: 'Hello ø 🌍' }, { value: 2 }]);
});

test('wire-size calculation matches the encoded frame', () => {
  const message = { text: 'Hello ø 🌍', values: [1, 2, 3] };
  assert.equal(frameByteLength(message), encodeFrame(message).length);
});

test('encoder and decoder reject oversized frames', () => {
  // The code names the cause in the error reply; no acceptance is claimed,
  // because a reply can fail after its operation was done.
  assert.throws(() => encodeFrame({ value: 'x'.repeat(MAX_FRAME_BYTES) }), error => /exceeds limit/.test(error.message) && error.code === 'frame_too_large' && error.acceptance === undefined);
  let failure;
  const decode = decodeFrames(() => assert.fail('oversized frame decoded'), error => { failure = error; });
  const header = Buffer.alloc(4);
  header.writeUInt32BE(MAX_FRAME_BYTES + 1);
  decode(header);
  assert.match(failure.message, /invalid runtime frame length/);
});

test('decoder stops parsing buffered frames until bounded consumer resumes it', () => {
  const messages = [];
  const decode = decodeFrames(message => {
    messages.push(message);
    return messages.length !== 1;
  }, error => { throw error; });
  decode(Buffer.concat([encodeFrame({ value: 1 }), encodeFrame({ value: 2 })]));
  assert.deepEqual(messages, [{ value: 1 }]);
  decode.resume();
  assert.deepEqual(messages, [{ value: 1 }, { value: 2 }]);
});

test('reentrant resume reports when buffered parsing immediately reapplies backpressure', () => {
  const messages = [];
  const decode = decodeFrames(message => {
    messages.push(message);
    return messages.length > 2;
  }, error => { throw error; });
  decode(Buffer.concat([encodeFrame({ value: 1 }), encodeFrame({ value: 2 }), encodeFrame({ value: 3 })]));
  assert.equal(decode.paused(), true);
  assert.equal(decode.resume(), false);
  assert.equal(decode.paused(), true);
  assert.deepEqual(messages, [{ value: 1 }, { value: 2 }]);
  assert.equal(decode.resume(), true);
  assert.deepEqual(messages, [{ value: 1 }, { value: 2 }, { value: 3 }]);
});

test('decoder exposes a bounded incomplete frame as part of transport admission', () => {
  const decode = decodeFrames(() => {}, error => { throw error; });
  const frame = encodeFrame({ payload: 'x'.repeat(1024) });
  decode(frame.subarray(0, 500));
  assert.equal(decode.bufferedBytes(), 500);
  decode(frame.subarray(500));
  assert.equal(decode.bufferedBytes(), 0);
});

test('reentrant decoder drain cannot resume a source that was paused again', async () => {
  const releases = [];
  let sourcePaused = false;
  let sourceResumes = 0;
  let decoder;
  const queue = new BoundedWorkQueue({
    highBytes: 1024 * 1024,
    highItems: 2,
    pause: () => { sourcePaused = true; },
    resume: () => {
      if (decoder.resume()) {
        sourcePaused = false;
        sourceResumes++;
      }
    },
  });
  const messages = [];
  decoder = decodeFrames((message, frameBytes) => {
    messages.push(message);
    let release;
    const blocked = new Promise(resolve => { release = resolve; });
    releases.push(release);
    return queue.add(frameBytes, () => blocked).accepting;
  }, error => { throw error; });

  decoder(Buffer.concat(Array.from({ length: 8 }, (_, value) => encodeFrame({ value }))));
  assert.equal(sourcePaused, true);
  assert.equal(messages.length, 2);

  releases[0]();
  await new Promise(resolve => setImmediate(resolve));
  assert.equal(messages.length, 3);
  assert.equal(decoder.paused(), true);
  assert.equal(sourcePaused, true);
  assert.equal(sourceResumes, 0);
  assert.ok(decoder.bufferedBytes() > 0);

  let released = 1;
  while (messages.length < 8 || released < releases.length) {
    while (released < releases.length) releases[released++]();
    await new Promise(resolve => setImmediate(resolve));
  }
  await queue.onIdle();
  assert.equal(decoder.bufferedBytes(), 0);
  assert.equal(sourcePaused, false);
  assert.equal(sourceResumes, 1);
});
