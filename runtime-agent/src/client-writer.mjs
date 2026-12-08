import { encodeFrame } from './framing.mjs';

export class ClientWriter {
  constructor(socket, limitBytes, onError = () => {}) {
    this.socket = socket;
    this.limitBytes = limitBytes;
    this.onError = onError;
    this.pendingBytes = 0;
    this.closed = false;
    this.tail = Promise.resolve();
    socket.once('close', () => { this.closed = true; });
  }

  send(message) {
    if (this.closed || this.socket.destroyed) return false;
    const frame = encodeFrame(message);
    if (this.pendingBytes + frame.length > this.limitBytes) {
      this.closed = true;
      this.socket.destroy(new Error('client queue limit exceeded'));
      return false;
    }
    this.pendingBytes += frame.length;
    this.tail = this.tail.then(() => this.write(frame)).catch(error => {
      this.closed = true;
      this.onError(error);
      this.socket.destroy(error);
    });
    return true;
  }

  async sendAndWait(message) {
    if (!this.send(message)) throw new Error('client writer is closed or full');
    const accepted = this.tail;
    await accepted;
    if (this.closed || this.socket.destroyed) throw new Error('client writer closed during transfer');
  }

  async write(frame) {
    try {
      if (this.closed || this.socket.destroyed) return;
      if (!this.socket.write(frame)) await this.waitForDrain();
    } finally {
      this.pendingBytes -= frame.length;
    }
  }

  waitForDrain() {
    return new Promise((resolve, reject) => {
      const cleanup = () => {
        this.socket.off('drain', drained);
        this.socket.off('error', failed);
        this.socket.off('close', closed);
      };
      const drained = () => { cleanup(); resolve(); };
      const failed = error => { cleanup(); reject(error); };
      const closed = () => { cleanup(); resolve(); };
      this.socket.once('drain', drained);
      this.socket.once('error', failed);
      this.socket.once('close', closed);
    });
  }

  close() {
    this.closed = true;
    this.socket.destroy();
  }

  onIdle() { return this.tail; }
}
