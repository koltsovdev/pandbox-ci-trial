import { useEffect, useId, useRef, useState } from "react";
import { APIError, api, type SandboxLimitApplication, type SandboxLimitIssueCode, type SandboxLimits } from "../../api";
import { Button } from "../../ui/Button";
import { Field } from "../../ui/Field";
import { NumberField } from "../../ui/NumberField";
import { Select } from "../../ui/Select";
import { SettingsGroup } from "../../ui/SettingsGroup";
import { formatNumber } from "../../ui/formatNumber";
import { isAuthInterruption } from "../auth/authOutcome";
import "./sandbox-limits.css";

const bytesPerGB = 2 ** 30;
const applicationUnconfirmed = "Application unconfirmed. Use Reapply to retry the saved limits.";
const cpuOptions = Array.from({ length: 10 }, (_, index) => {
  const percent = (index + 1) * 10;
  return { value: String(percent), title: `${percent}%` };
});
const cpuChoices = () => ({ groups: [{ options: cpuOptions }] });

const issueLabel: Record<SandboxLimitIssueCode, string> = {
  cpu_quota_conflict: "An operator CPU quota is already set",
  identity_conflict: "Sandbox identity changed",
  update_rejected: "Docker rejected the update",
  unconfirmed: "Update could not be confirmed",
};

function checkedLimits(state: SandboxLimits) {
  if (!Number.isSafeInteger(state?.settings?.revision)) throw new Error("Invalid sandbox limits response");
  return state;
}

function ApplicationResult({ result }: { result: SandboxLimitApplication }) {
  return <div className="sandbox-limits-result">
    <p role="status">
      {result.total === null ? "Application unconfirmed. Sandbox inventory could not be read."
        : `Applied to ${result.applied} of ${result.total} sandboxes.`}
      {result.failed > 0 && ` ${result.failed} failed.`}
      {result.unconfirmed > 0 && ` ${result.unconfirmed} unconfirmed.`}
    </p>
    {!!result.issues?.length && <ul aria-label="Sandbox limit application issues">
      {result.issues.map(issue => <li key={issue.container_id}>
        <code title={issue.container_id}>{issue.container_id.slice(0, 12)}</code>{" "}{issueLabel[issue.code] ?? "Update could not be confirmed"}
      </li>)}
    </ul>}
  </div>;
}

export function SandboxLimitsSettings() {
  const id = useId();
  const [state, setState] = useState<SandboxLimits>();
  const [cpuDraft, setCPUDraft] = useState<number>();
  const [memoryDraft, setMemoryDraft] = useState<string>();
  const [operation, setOperation] = useState<"apply" | "refresh">();
  const [error, setError] = useState("");
  const pending = useRef(false);

  async function refresh(signal?: AbortSignal) {
    const timeout = AbortSignal.timeout(5_000);
    try {
      const next = checkedLimits(await api.sandboxLimits(signal ? AbortSignal.any([signal, timeout]) : timeout));
      if (signal?.aborted) return;
      setState(next);
      return next;
    } catch (reason) {
      if (!signal?.aborted && !isAuthInterruption(reason)) setError("Could not load sandbox limits.");
    }
  }

  useEffect(() => {
    const load = new AbortController();
    void refresh(load.signal);
    return () => load.abort();
  }, []);

  async function refreshCapacity() {
    if (pending.current) return;
    pending.current = true;
    setOperation("refresh");
    setError("");
    try {
      await refresh();
    } finally {
      pending.current = false;
      setOperation(undefined);
    }
  }

  const capacity = state?.capacity;
  const maximum = capacity ? Math.floor(capacity.memory_bytes / bytesPerGB) : 0;
  const revision = state?.settings.revision ?? 0;
  const cpu = cpuDraft ?? state?.settings.cpu_percent ?? 100;
  const memory = memoryDraft ?? String(state?.settings.memory_gb ?? (maximum || ""));
  const memoryGB = Number(memory);
  const valid = maximum > 0 && Number.isInteger(memoryGB) && memoryGB >= 1 && memoryGB <= maximum;
  const busy = operation !== undefined;

  function clearDrafts() {
    setCPUDraft(undefined);
    setMemoryDraft(undefined);
  }

  async function recoverApplication(reapply: boolean) {
    const latest = await refresh();
    if (reapply) {
      setError(applicationUnconfirmed);
      return;
    }
    if (!latest) {
      setError("Save outcome unknown. Reopen Account to check the saved limits.");
      return;
    }
    const saved = latest.settings;
    if (saved.revision === revision) {
      setError("The save did not complete. Try Save again.");
      return;
    }
    clearDrafts();
    setError(saved.revision > revision && saved.cpu_percent === cpu && saved.memory_gb === memoryGB
      ? applicationUnconfirmed
      : "The saved limits changed. Review them before saving again.");
  }

  async function apply(reapply: boolean) {
    if (!state || pending.current || (reapply ? revision === 0 : !valid)) return;
    pending.current = true;
    setOperation("apply");
    setError("");
    setState({ ...state, apply: undefined });
    try {
      const signal = AbortSignal.timeout(35_000);
      const saved = reapply
        ? await api.reapplySandboxLimits(revision, signal)
        : await api.saveSandboxLimits(revision, cpu, memoryGB, signal);
      setState(checkedLimits(saved));
      if (!reapply) clearDrafts();
    } catch (reason) {
      if (isAuthInterruption(reason)) return;
      if (reason instanceof APIError && reason.code === "revision_conflict") {
        clearDrafts();
        await refresh();
        setError("Sandbox limits changed. Review the saved limits and try again.");
      } else if (reason instanceof APIError && reason.code === "engine_capacity_unknown") {
        setState({ ...state, capacity: null, apply: undefined });
        setError("Engine capacity is unknown. Refresh before applying limits.");
      } else if (reason instanceof APIError && reason.code === "invalid_sandbox_limits") {
        await refresh();
        setError("Choose a whole number of GB within the Engine’s memory.");
      } else {
        await recoverApplication(reapply);
      }
    } finally {
      pending.current = false;
      setOperation(undefined);
    }
  }

  return <section aria-labelledby={id + "-title"}>
    <h3 id={id + "-title"}>Sandbox resource limits</h3>
    <SettingsGroup className="sandbox-limits">
      <form aria-labelledby={id + "-title"} onSubmit={event => { event.preventDefault(); void apply(false); }}>
        <p className="sandbox-limits-state">{state
          ? revision === 0 ? "No limits saved. A save applies these limits to each sandbox." : "The saved limits apply to each sandbox."
          : error ? "Saved limits are unavailable." : "Loading limits…"}</p>
        <div className="sandbox-limits-fields">
          <Field label="CPU limit" htmlFor={id + "-cpu"}>
            <Select id={id + "-cpu"} label="CPU limit" value={String(cpu)} display={`${cpu}%`}
              describedBy={id + "-cpu-capacity"} getOptions={cpuChoices} disabled={!maximum || busy}
              onChange={value => setCPUDraft(Number(value))} />
            <span id={id + "-cpu-capacity"} className="sandbox-limit-hint">
              {capacity ? `Of ${formatNumber(capacity.cpus)} Engine CPUs` : "Engine CPU capacity unknown"}
            </span>
          </Field>
          <Field label="Memory limit" htmlFor={id + "-memory"}>
            <NumberField id={id + "-memory"} unit="GB" min={1} max={maximum || undefined} step={1}
              aria-describedby={id + "-memory-capacity"} value={memory} disabled={!maximum || busy}
              onChange={event => setMemoryDraft(event.currentTarget.value)} />
            <span id={id + "-memory-capacity"} className="sandbox-limit-hint">
              {capacity ? `Of ${formatNumber(capacity.memory_bytes / bytesPerGB)} GB in the whole Engine` : "Engine memory capacity unknown"}
            </span>
          </Field>
        </div>
        <div className="sandbox-limits-warnings">
          {cpu < 100 && <p>A low CPU limit can slow down the terminal and agents in the sandbox.</p>}
          <p>Lowering the memory limit can kill processes in running sandboxes if they use more than the new limit.</p>
        </div>
        <div className="sandbox-limits-actions">
          <Button type="submit" appearance="compact" disabled={!valid || busy}>Save limits</Button>
          {revision > 0 && <Button appearance="compact" variant="secondary" disabled={busy} onClick={() => void apply(true)}>Reapply</Button>}
          {!capacity && (state || error || operation === "refresh") && <Button appearance="compact" variant="secondary" disabled={busy} onClick={() => void refreshCapacity()}>Refresh</Button>}
        </div>
        {operation === "apply" && <p role="status" className="sandbox-limit-hint">Applying limits…</p>}
        {error && <p role="alert" className="sandbox-limits-error">{error}</p>}
        {state?.apply && <ApplicationResult result={state.apply} />}
        {revision > 0 && <p className="sandbox-limit-hint">If a save is interrupted, use Reapply to apply the saved limits again.</p>}
      </form>
    </SettingsGroup>
  </section>;
}
