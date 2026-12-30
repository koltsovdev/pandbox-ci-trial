import { useEffect, useState } from "react";
import { isAuthInterruption } from "../auth/authOutcome";

// One read waits this long; a visible page reads again this often.
const readTimeoutMs = 5_000;
const refreshIntervalMs = 15_000;

/** The last value read, and whether the latest read failed. `read` must be stable. */
export function useLiveReading<T>(read: (signal: AbortSignal) => Promise<T>) {
  const [value, setValue] = useState<T>();
  const [stale, setStale] = useState(false);

  useEffect(() => {
    const controller = new AbortController();
    let reading = false;
    async function refresh() {
      if (document.hidden || reading) return;
      reading = true;
      try {
        const next = await read(AbortSignal.any([controller.signal, AbortSignal.timeout(readTimeoutMs)]));
        if (controller.signal.aborted) return;
        setValue(next);
        setStale(false);
      } catch (error) {
        if (!controller.signal.aborted && !isAuthInterruption(error)) setStale(true);
      } finally {
        reading = false;
      }
    }
    void refresh();
    const tick = window.setInterval(refresh, refreshIntervalMs);
    document.addEventListener("visibilitychange", refresh);
    return () => {
      controller.abort();
      window.clearInterval(tick);
      document.removeEventListener("visibilitychange", refresh);
    };
  }, [read]);

  return { value, stale };
}
