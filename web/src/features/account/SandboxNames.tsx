import { useCallback, useEffect, useId, useState } from "react";
import { APIError, api, type SandboxNames as Names } from "../../api";
import { Select } from "../../ui/Select";
import { SettingsRow } from "../../ui/SettingsRow";
import { isAuthInterruption, resourceError } from "../auth/authOutcome";
import "./sandbox-names.css";

/** The set new sandboxes take their names from. */
export function SandboxNames() {
  const id = useId();
  const [names, setNames] = useState<Names>();
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);
  useEffect(() => {
    const read = new AbortController();
    api.sandboxNames(read.signal).then(value => {
      if (!read.signal.aborted) setNames(value);
    }).catch(reason => {
      if (!read.signal.aborted && !isAuthInterruption(reason)) setError(resourceError(reason, "Could not load sandbox names."));
    });
    return () => read.abort();
  }, []);

  const save = async (set: string) => {
    if (!names || busy || set === names.set) return;
    setBusy(true);
    setError("");
    try {
      setNames(await api.saveSandboxNames(names.revision, set));
    } catch (reason) {
      if (reason instanceof APIError && reason.code === "revision_conflict") {
        setNames(await api.sandboxNames().catch(() => undefined));
      }
      if (!isAuthInterruption(reason)) setError(resourceError(reason, "Could not save the sandbox names."));
    } finally {
      setBusy(false);
    }
  };

  const getOptions = useCallback(() => ({
    groups: [{ options: (names?.sets ?? []).map(({ key, label, examples }) => ({
      value: key, title: label, description: <span className="sandbox-name-examples">{examples.join(", ")}</span>,
    })) }],
  }), [names]);
  const current = names?.sets.find(({ key }) => key === names.set);

  return <SettingsRow className="sandbox-names" label="Names for new sandboxes"
    detail={error ? <small id={id + "-error"} role="alert">{error}</small> : undefined}>
    <Select label="Names for new sandboxes" optionsLabel="Name sets" describedBy={error ? id + "-error" : undefined}
      value={names?.set ?? null} display={current?.label ?? (error ? "Unavailable" : "Loading…")}
      disabled={!names || busy} getOptions={getOptions} onChange={set => void save(set)} />
  </SettingsRow>;
}
