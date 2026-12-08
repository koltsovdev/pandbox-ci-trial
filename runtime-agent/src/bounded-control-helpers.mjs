import PQueue from 'p-queue';

function capacityError() {
  const error = new Error('Sandbox control helper capacity is exhausted');
  Object.assign(error, { code: 'control_capacity', safeMessage: error.message, retryable: true });
  return error;
}
// File transfers and short inspect/cache/label helpers share a single task
// budget. A timeout/rejected promise cannot release a still-existing child.
export function createControlHelperBudget({ limit = 4, queueLimit = 32, requestBudgetMillis = 5000 } = {}) {
  let active = 0;
  const queue = new PQueue({ concurrency: 1 });
  const acquire = () => {
    if (active >= limit) throw capacityError();
    active++; let released = false;
    return () => { if (!released) { released = true; active--; } };
  };
  return {
    acquire,
    snapshot: () => ({ active, queued: queue.size, running: queue.pending }),
    run(operation) {
      if (queue.size >= queueLimit) return Promise.reject(capacityError());
      const due = performance.now() + requestBudgetMillis;
      let callerExpired = false;
      const work = queue.add(async () => {
        if (callerExpired || performance.now() >= due) throw capacityError();
        const release = acquire();
        let result;
        try {
          result = operation();
          if (result?.child) result.child.once('close', release);
          return await result;
        } finally { if (!result?.child) release(); }
      });
      let timer;
      const expired = new Promise((_, reject) => {
        timer = setTimeout(() => {
          callerExpired = true;
          reject(Object.assign(new Error('Control helper response was not confirmed within budget'), {
          code: 'control_timeout', safeMessage: 'Control helper response was not confirmed within budget', retryable: true,
          }));
        }, requestBudgetMillis);
      });
      // PQueue retains the underlying worker/child. Only the caller stops
      // waiting; a deadline must not mint capacity for another real process.
      return Promise.race([work, expired]).finally(() => clearTimeout(timer));
    },
  };
}
