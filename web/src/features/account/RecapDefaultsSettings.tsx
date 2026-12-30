import { useEffect, useId, useRef, useState } from "react";
import { APIError, api, type RecapDefaults } from "../../api";
import { SettingsGroup } from "../../ui/SettingsGroup";
import { SettingsRow } from "../../ui/SettingsRow";
import { Switch } from "../../ui/Switch";
import { isAuthInterruption, resourceError } from "../auth/authOutcome";
import { SandboxNames } from "./SandboxNames";

export function RecapDefaultsSettings() {
  const id = useId();
  const [setting, setSetting] = useState<RecapDefaults>();
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);
  const pending = useRef(false);
  useEffect(() => {
    const read = new AbortController();
    api.recapDefaults(read.signal).then(value => {
      if (!read.signal.aborted) setSetting(value);
    }).catch(reason => {
      if (!read.signal.aborted && !isAuthInterruption(reason)) {
        setError(resourceError(reason, "Could not load session summary defaults."));
      }
    });
    return () => read.abort();
  }, []);

  const save = async (enabled: boolean) => {
    if (!setting || pending.current) return;
    pending.current = true;
    setBusy(true);
    setError("");
    try {
      setSetting(await api.saveRecapDefaults(setting.revision, enabled));
    } catch (reason) {
      if (reason instanceof APIError && reason.code === "revision_conflict") {
        setSetting(await api.recapDefaults().catch(() => undefined));
      }
      if (!isAuthInterruption(reason)) setError(resourceError(reason, "Could not save the default summary setting."));
    } finally {
      pending.current = false;
      setBusy(false);
    }
  };

  return <section aria-labelledby={id + "-heading"}>
    <h3 id={id + "-heading"}>Sessions</h3>
    <SettingsGroup>
      <SettingsRow label="Summary for new agent tabs and sessions" labelID={id + "-label"} labelFor={id} detail={error ? <small id={id + "-error"} role="alert">{error}</small> : undefined}>
        <Switch id={id} aria-labelledby={id + "-label"} aria-describedby={error ? id + "-error" : undefined} checked={setting?.recap_enabled ?? false}
          disabled={!setting || busy} onChange={event => void save(event.currentTarget.checked)} />
      </SettingsRow>
      <SandboxNames />
    </SettingsGroup>
  </section>;
}
