import type { SandboxEngineCapacity, SandboxLimits, SandboxLimitSettings, SandboxPool, SandboxPoolAmount } from "../../api";
import { Disclosure, DisclosureIndicator } from "../../ui/Disclosure";
import { formatCount, formatNumber } from "../../ui/formatNumber";
import { bytesToGiB, formatVCPU } from "./series";

const toolPreparation = "tool-preparation";
const reasons: Record<string, string> = {
  cgroup_v1: "Docker needs cgroup v2.",
  cgroup_driver_systemd: "The systemd sandbox slice is unavailable.",
  capacity_insufficient: "Docker has too little CPU or memory to keep a reserve.",
  cgroup_kill_missing: "The Linux kernel needs cgroup.kill to run sandboxes.",
  slice_unverified: "Pandbox could not verify the systemd CPU and memory limits.",
};
const cpu = (value: SandboxPoolAmount) => value.nano_cpus / 1e9;
const memory = (value: SandboxPoolAmount) => bytesToGiB(value.memory_bytes);
const units = { vCPU: formatVCPU, GiB: formatNumber };
type Unit = keyof typeof units;
const amount = (value: number, unit: Unit) => `${units[unit](value)} ${unit}`;
const both = (value: SandboxPoolAmount) => `${amount(cpu(value), "vCPU")} · ${amount(memory(value), "GiB")}`;

/** What the Manager reports for sandboxes: the pool, or the saved limits without one. */
export function PoolSummary({ limits }: { limits: SandboxLimits }) {
  const { pool, settings, capacity } = limits;
  if (!pool || pool.outcome === "unavailable") return <>
    {pool && <PoolWaiting pool={pool} />}
    <SavedLimits settings={settings} capacity={capacity} />
  </>;
  if (pool.outcome !== "protected" || !pool.applied) return <PoolWaiting pool={pool} />;
  return <ProtectedPool pool={pool} limit={pool.applied} />;
}

// The whole share of the applied pool, from the raw nanoCPUs or bytes.
const share = (used: number, limit: number) => limit > 0 ? Math.round(used / limit * 100) : undefined;

function Meter({ label, value, limit, unit, percent }: {
  label: string; value?: number; limit: number; unit: Unit; percent?: number;
}) {
  return <div className="pool-reading">
    <div><strong>{label}</strong><span>
      {value === undefined
        ? `Usage unavailable (limit ${amount(limit, unit)})`
        : `${units[unit](value)} of ${amount(limit, unit)}`}
    </span></div>
    {value !== undefined && <div className="pool-bar">
      <meter aria-label={label} min={0} max={limit} value={value} />
      {percent !== undefined && <span className="pool-percent">{percent}%</span>}
    </div>}
  </div>;
}

function PoolWaiting({ pool }: { pool: SandboxPool }) {
  const rooms = pool.affected?.filter(id => id !== toolPreparation) ?? [];
  const reason = pool.reason && reasons[pool.reason];
  if (pool.outcome === "unavailable") return <p className="pool-waiting">
    No shared limit. {reason} Sandboxes can compete with system services for resources.
  </p>;
  return <div className="pool-waiting">
    <strong>New sandboxes are waiting</strong>
    {pool.outcome !== "close_sandboxes" && <p>{reason || "Pandbox could not confirm the shared limit."}</p>}
    {!!rooms.length && <>
      <p>Close these sandboxes to activate the shared limit.</p>
      <ul aria-label="Sandboxes to close">
        {rooms.map(sessionID => <li key={sessionID}><code>{sessionID}</code></li>)}
      </ul>
    </>}
    {pool.affected?.includes(toolPreparation) && <p>Wait for tool preparation to finish.</p>}
  </div>;
}

function ProtectedPool({ pool, limit }: { pool: SandboxPool; limit: SandboxPoolAmount }) {
  const { usage } = pool;
  return <>
    <div className="pool-readings">
      <Meter label="CPU" value={usage && cpu(usage)} limit={cpu(limit)} unit="vCPU"
        percent={usage && share(usage.nano_cpus, limit.nano_cpus)} />
      <Meter label="Memory" value={usage && memory(usage)} limit={memory(limit)} unit="GiB"
        percent={usage && share(usage.memory_bytes, limit.memory_bytes)} />
    </div>
    {pool.cpu_update_pending
      ? <p className="pool-waiting">Some sandboxes may still have a lower CPU limit.</p>
      : <p>One sandbox can use all available CPU. Active sandboxes and services share it automatically.</p>}
    <PoolAllocation pool={pool} limit={limit} />
  </>;
}

function PoolAllocation({ pool, limit }: { pool: SandboxPool; limit: SandboxPoolAmount }) {
  const { budget, sandbox, containers } = pool;
  return <Disclosure summary={<summary><DisclosureIndicator>How are resources allocated?</DisclosureIndicator></summary>}>
    {budget && <dl>
      <dt>Docker capacity</dt><dd>{both(budget.capacity)}</dd>
      <dt>Outside the sandbox pool</dt><dd>{both(budget.reserved)}</dd>
      <dt>For all sandboxes together</dt><dd>{both(limit)}</dd>
      {sandbox && <><dt>Memory limit for each new sandbox</dt><dd>{amount(memory(sandbox), "GiB")}</dd></>}
    </dl>}
    {/* The pool sets it from half its memory; limits saved before the pool do not change it. */}
    {budget && sandbox && <p>
      Each new sandbox gets half of the memory for all sandboxes. Existing sandboxes keep the memory limit they were created with.
    </p>}
    {budget?.host_physical_cpus && <p>
      Pandbox calculates the CPU limit using the smaller of the Mac’s {formatCount(budget.host_physical_cpus, "physical core")} and
      Docker’s {formatCount(cpu(budget.capacity), "vCPU")}. The limit applies inside Docker.
    </p>}
    <p>Sandboxes, their services and tool preparation count toward the shared limit. Other containers can use resources outside it.</p>
    {containers && <p>
      Running now · {formatCount(containers.sandboxes, "sandbox", "sandboxes")}, {formatCount(containers.services, "service")}, {formatCount(containers.preparation, "tool preparation")}.
    </p>}
  </Disclosure>;
}

// Without a pool each new sandbox gets the saved limits, if there are any.
// Its CPU limit is a share of Docker's CPUs, known only with the capacity.
function SavedLimits({ settings, capacity }: { settings: SandboxLimitSettings; capacity: SandboxEngineCapacity | null }) {
  const { revision, cpu_percent: percent, memory_gb: memoryGB } = settings;
  if (!revision || (percent === undefined && memoryGB === undefined)) {
    return <p>No CPU or memory limits are set. New sandboxes can use all of Docker’s CPU and memory.</p>;
  }
  return <>
    <dl aria-label="Limits for each new sandbox">
      {percent !== undefined && <>
        <dt>CPU limit for each new sandbox</dt>
        <dd>{capacity
          ? `${amount(capacity.cpus * percent / 100, "vCPU")} (${percent}% of Docker’s ${formatCount(capacity.cpus, "vCPU")})`
          : `${percent}% of Docker’s CPUs. The vCPU count is known once Docker reports its capacity.`}</dd>
      </>}
      {memoryGB !== undefined && <><dt>Memory limit for each new sandbox</dt><dd>{amount(memoryGB, "GiB")}</dd></>}
    </dl>
    <p>Existing sandboxes keep the limits they were created with.</p>
  </>;
}
