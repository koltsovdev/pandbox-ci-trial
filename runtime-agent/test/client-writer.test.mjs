import test from 'node:test';
import assert from 'node:assert/strict';
import { EventEmitter } from 'node:events';
import { ClientWriter } from '../src/client-writer.mjs';
import { decodeFrames } from '../src/framing.mjs';

class SlowSocket extends EventEmitter {
  constructor() {
    super();
    this.destroyed = false;
    this.frames = [];
  }

  write(frame) {
    this.frames.push(Buffer.from(frame));
    setImmediate(() => this.emit('drain'));
    return false;
  }

  destroy(error) {
    if (this.destroyed) return;
    this.destroyed = true;
    if (error) this.emit('error', error);
    this.emit('close');
  }
}

test('client writer preserves order across stream backpressure', async () => {
  const socket = new SlowSocket();
  socket.on('error', () => {});
  const writer = new ClientWriter(socket, 1024);
  assert.equal(writer.send({ sequence: 1 }), true);
  assert.equal(writer.send({ sequence: 2 }), true);
  await writer.onIdle();
  const messages = [];
  const decode = decodeFrames(message => messages.push(message), error => { throw error; });
  decode(Buffer.concat(socket.frames));
  assert.deepEqual(messages, [{ sequence: 1 }, { sequence: 2 }]);
  assert.equal(writer.pendingBytes, 0);
});

test('client writer disconnects before its byte queue can exceed the limit', async () => {
  const socket = new SlowSocket();
  socket.on('error', () => {});
  const writer = new ClientWriter(socket, 16);
  assert.equal(writer.send({ payload: 'larger than the configured budget' }), false);
  assert.equal(socket.destroyed, true);
  assert.equal(writer.pendingBytes, 0);
});

test('snapshot-style producer waits for drain instead of accumulating its full history', async () => {
  const socket = new SlowSocket();
  socket.on('error', () => {});
  const writer = new ClientWriter(socket, 1024);
  for (let sequence = 0; sequence < 500; sequence++) {
    await writer.sendAndWait({ sequence, payload: 'x'.repeat(256) });
    assert.ok(writer.pendingBytes <= 1024);
    assert.equal(socket.destroyed, false);
  }
  assert.equal(socket.frames.length, 500);
});
