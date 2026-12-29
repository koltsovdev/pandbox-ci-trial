import { useId } from "react";
import { api } from "../../api";
import { SettingsGroup } from "../../ui/SettingsGroup";
import { PoolSummary } from "./PoolSummary";
import { SandboxCount } from "./SandboxCount";
import { useLiveReading } from "./useLiveReading";
import "./sandbox-resources.css";

async function readLimits(signal: AbortSignal) {
  const limits = await api.sandboxLimits(signal);
  // Without a pool the saved limits apply; a pool always names its outcome.
  if (!limits.settings || (limits.pool && !limits.pool.outcome)) throw new Error("Incomplete sandbox limits");
  return limits;
}

export function SandboxResources() {
  const id = useId();
  const { value: limits, stale } = useLiveReading(readLimits);
  const pool = limits?.pool;

  return <SettingsGroup className="sandbox-resources" role="region" aria-labelledby={id}>
    <header>
      <h3 id={id}>Sandbox resources</h3>
      {!stale && pool?.outcome === "protected" && pool.applied &&
        <span className="pool-active">Shared limit active</span>}
    </header>
    <SandboxCount />
    {stale && <p role="status" className="pool-waiting">
      {limits ? "Could not update usage. Showing the last reading." : "Resource limits are unavailable. Retrying automatically."}
    </p>}
    {!limits && !stale && <p>Loading resources…</p>}
    {limits && <PoolSummary limits={limits} />}
  </SettingsGroup>;
}
