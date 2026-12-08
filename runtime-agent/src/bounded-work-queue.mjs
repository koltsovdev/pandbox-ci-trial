import PQueue from 'p-queue';

// Serializes one mutable resource while applying backpressure before queued
// closures can retain an unbounded amount of input/output data.
export class BoundedWorkQueue {
  constructor({ highBytes, lowBytes = Math.floor(highBytes / 2), highItems = 256, pause = () => {}, resume = () => {}, onError = () => {}, onState = () => {} }) {
    this.highBytes = highBytes;
    this.lowBytes = lowBytes;
    this.highItems = highItems;
    this.pauseSource = pause;
    this.resumeSource = resume;
    this.onError = onError;
    this.onState = onState;
    this.pendingBytes = 0;
    this.pendingItems = 0;
    this.paused = false;
    this.queue = new PQueue({ concurrency: 1 });
  }

  add(bytes, operation, options = {}) {
    this.pendingBytes += bytes;
    this.pendingItems++;
    if (!this.paused && (this.pendingBytes >= this.highBytes || this.pendingItems >= this.highItems)) {
      this.paused = true;
      this.pauseSource();
    }
    this.report();
    const promise = this.queue.add(async () => {
      try { return await operation(); }
      finally {
        this.pendingBytes -= bytes;
        this.pendingItems--;
        if (this.paused && this.pendingBytes <= this.lowBytes && this.pendingItems < this.highItems) {
          this.paused = false;
          this.resumeSource();
        }
        this.report();
      }
    }, options);
    void promise.catch(this.onError);
    return { promise, accepting: !this.paused };
  }

  onIdle() { return this.queue.onIdle(); }

  // Unlike onIdle(), this is a finite FIFO boundary: work accepted after the
  // call cannot postpone the barrier indefinitely.
  barrier() { return this.queue.add(() => {}); }

  report() {
    try { this.onState({ pendingBytes: this.pendingBytes, pendingItems: this.pendingItems, paused: this.paused }); }
    catch (error) { this.onError(error); }
  }
}
