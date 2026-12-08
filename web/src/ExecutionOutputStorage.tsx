import { useProtectedRead } from "./features/auth/useProtectedRead";
import { isAuthInterruption, resourceError } from "./features/auth/authOutcome";
import { useRef, useState } from "react";
import { api, type ExecutionOutputPolicy } from "./api";

import { RetentionLimitForm } from "./RetentionLimitForm";
import { DateTime } from "./ui/DateTime";
import { Tooltip } from "./ui/Tooltip";

const GiB = 1024 ** 3;
export function ExecutionOutputStorage({ readOnly = false }: { readOnly?: boolean }) {
  const [policy, setPolicy] = useState<ExecutionOutputPolicy | null>(null);
  const [value, setValue] = useState("");
  const [error, setError] = useState("");
  const [usageUnavailable, setUsageUnavailable] = useState(false);
  const [saving, setSaving] = useState(false);
  const [saved, setSaved] = useState(false);
  const generation = useRef(0);
  const dirty = useRef(false);
  const revision = useRef(0);
  useProtectedRead(() => {
    let active = true;
    const load = async () => {
      const observed = generation.current;
      try {
        const result = await api.executionOutputPolicy();
        if (
          !active ||
          observed !== generation.current ||
          result.policy.revision < revision.current
        )
          return;
        revision.current = result.policy.revision;
        setUsageUnavailable(false);
        if (readOnly) setError("");
        setPolicy((previous) =>
          previous && previous.revision > result.policy.revision
            ? previous
            : result.policy,
        );
        if (!dirty.current)
          setValue(
            String(result.policy.execution_output_storage_limit_bytes / GiB),
          );
      } catch (reason) {
        if (isAuthInterruption(reason)) return;
        if (active && observed === generation.current) {
          setUsageUnavailable(true);
          setError("Execution output storage settings are unavailable.");
        }
      }
    };
    void load();
    const focus = () => {
      void load();
    };
    window.addEventListener("focus", focus);
    return () => {
      active = false;
      window.removeEventListener("focus", focus);
    };
  }, [readOnly]);
  const bytes = Number(value) * GiB;
  const valid =
    value.trim() !== "" &&
    Number.isSafeInteger(bytes) &&
    bytes >= 4 * 1024 ** 2;
  const lowering =
    policy !== null &&
    valid &&
    bytes < policy.execution_output_storage_limit_bytes;
  const canSave = policy && valid && !saving &&
    (bytes !== policy.execution_output_storage_limit_bytes || policy.status === "blocked" || Boolean(error));
  const save = async () => {
    if (!policy || !canSave) return;
    generation.current++;
    setSaving(true);
    setSaved(false);
    setError("");
    try {
      const result = await api.saveExecutionOutputPolicy(
        policy.revision,
        bytes,
      );
      generation.current++;
      revision.current = result.policy.revision;
      setPolicy(result.policy);
      setUsageUnavailable(false);
      setValue(
        String(result.policy.execution_output_storage_limit_bytes / GiB),
      );
      dirty.current = false;
      setSaved(true);
    } catch (failure) {
      setError(
        resourceError(
          failure,
          "Could not save execution output storage settings.",
        ),
      );
    } finally {
      setSaving(false);
    }
  };
  if (readOnly) {
    const observed = !usageUnavailable && policy?.usage_known ? policy : null;
    const retained = observed ? `${(observed.retained_bytes / GiB).toFixed(3)} GiB` : "Unavailable";
    const measuredAt = observed?.usage_observed_at;
    return (
      <section className="settings-section" aria-label="Execution output storage">
        <h3>Execution output storage</h3>
        {policy && (
          <p>
            Retained usage:{" "}
            {measuredAt ? (
              <Tooltip label={<span>Last measured: <DateTime value={measuredAt} /></span>}>
                <span tabIndex={0}>{retained}</span>
              </Tooltip>
            ) : retained}
          </p>
        )}
        {error && <p role="alert">{error}</p>}
      </section>
    );
  }

  const pending = policy !== null && policy.status !== "applied";
  const feedback = policy?.status === "blocked"
    ? policy.reason === "output_capture_unavailable"
      ? "Execution output storage needs recovery."
      : "Waiting for retained Sandboxes to become reachable."
    : pending ? "Applying storage limit…" : saved ? "Saved" : "";

  return (
    <RetentionLimitForm
      id="execution-output"
      label="Execution output limit"
      formName="Execution output storage"
      limitBytes={policy?.execution_output_storage_limit_bytes}
      usedBytes={!usageUnavailable && policy?.usage_known ? policy.retained_bytes : undefined}
      usageObservedAt={!usageUnavailable && policy?.usage_known ? policy.usage_observed_at : undefined}
      input={{
        min: 4 / 1024,
        value,
        disabled: !policy || saving,
        "aria-invalid": Boolean(policy && !valid),
        onChange: event => {
          dirty.current = true;
          setSaved(false);
          setValue(event.currentTarget.value);
        },
      }}
      canSave={Boolean(canSave)}
      saving={saving}
      warning={lowering ? "Lowering this limit may remove older execution output." : undefined}
      onSubmit={event => { event.preventDefault(); void save(); }}
    >
      <p className="account-feedback" role="status" data-saved={(saved && !pending) || undefined}>
        {feedback && <span>{feedback}</span>}
        {policy && (pending || policy.effective_limit_bytes !== policy.execution_output_storage_limit_bytes) && (
          <span className="account-effective-limit">{feedback && " "}Effective limit: {policy.effective_limit_bytes / GiB} GiB.</span>
        )}
      </p>
      {error && <p className="account-pair-error" role="alert">{error}</p>}
    </RetentionLimitForm>
  );
}
