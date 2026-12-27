import { useEffect, useId, useState } from "react";
import { api, type SandboxLimits } from "../../api";
import { SettingsGroup } from "../../ui/SettingsGroup";
import { isAuthInterruption } from "../auth/authOutcome";
import { PoolSummary } from "./PoolSummary";
import "./sandbox-resources.css";

// One read waits this long; a visible page reads again this often.
const readTimeoutMs = 5_000;
const refreshIntervalMs = 15_000;

/** The last sandbox limits read, and whether the latest read failed. */
function useSandboxLimits() {
  const [limits, setLimits] = useState<SandboxLimits>();
  const [stale, setStale] = useState(false);

  useEffect(() => {
    const controller = new AbortController();
    let reading = false;
    async function refresh() {
      if (document.hidden || reading) return;
      reading = true;
      try {
        const signal = AbortSignal.any([controller.signal, AbortSignal.timeout(readTimeoutMs)]);
        const next = await api.sandboxLimits(signal);
        if (controller.signal.aborted) return;
        // Without a pool the saved limits apply; a pool always names its outcome.
        if (!next.settings || (next.pool && !next.pool.outcome)) throw new Error("Incomplete sandbox limits");
        setLimits(next);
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
  }, []);

  return { limits, stale };
}

export function SandboxResources() {
  const id = useId();
  const { limits, stale } = useSandboxLimits();
  const pool = limits?.pool;

  return <SettingsGroup className="sandbox-resources" role="region" aria-labelledby={id}>
    <header>
      <h3 id={id}>Sandbox resources</h3>
      {!stale && pool?.outcome === "protected" && pool.applied &&
        <span className="pool-active">Shared limit active</span>}
    </header>
    {stale && <p role="status" className="pool-waiting">
      {limits ? "Could not update usage. Showing the last reading." : "Resource limits are unavailable. Retrying automatically."}
    </p>}
    {!limits && !stale && <p>Loading resources…</p>}
    {limits && <PoolSummary limits={limits} />}
  </SettingsGroup>;
}
