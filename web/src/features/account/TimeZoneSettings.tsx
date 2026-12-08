import { useCallback, useEffect, useId, useMemo, useRef, useState, type FormEvent } from "react";
import { APIError } from "../../api";
import { Button } from "../../ui/Button";
import { formatTimeZoneOffset, resolveTimeZoneName } from "../../ui/DateTime";
import { Select } from "../../ui/Select";
import { SettingsGroup } from "../../ui/SettingsGroup";
import { SettingsRow } from "../../ui/SettingsRow";
import { isAuthInterruption, resourceError } from "../auth/authOutcome";
import { useOwnerTimeZone } from "./OwnerTimeZoneProvider";
import "./time-zone.css";

const fallbackZones = [
  "Africa/Johannesburg", "America/Chicago", "America/Los_Angeles", "America/New_York",
  "America/Sao_Paulo", "Asia/Dubai", "Asia/Kolkata", "Asia/Singapore", "Asia/Tokyo",
  "Australia/Sydney", "Europe/Berlin", "Europe/Kyiv", "Europe/London", "Pacific/Auckland",
];

function timeZoneOptions(catalog: string[], savedZone: string, query: string, now: number) {
  const search = query.trim();
  const normalized = search.toLowerCase().replaceAll(" ", "_");
  const matches = catalog.filter(zone => zone.toLowerCase().includes(normalized));
  if (/^[A-Za-z][\w+./-]*$/.test(search) && !matches.some(zone => zone.toLowerCase() === normalized)) {
    const resolved = resolveTimeZoneName(search);
    if (resolved) matches.push(resolved);
  }
  return {
    groups: [{ options: [...new Set([...matches, "UTC", savedZone])].map(value => ({
      value, title: value, meta: formatTimeZoneOffset(value, now) ?? "Offset unavailable",
    })) }],
    message: matches.length === 0 ? "No other time zones match." : undefined,
  };
}

export function TimeZoneSettings() {
  const { confirmed, status, refreshFailed, reload, save } = useOwnerTimeZone();
  const id = useId();
  const trigger = useRef<HTMLButtonElement>(null);
  const inFlight = useRef(false);
  const restoreFocus = useRef(false);
  const [draft, setDraft] = useState<{ value: string; revision: number } | null>(null);
  const [saving, setSaving] = useState(false);
  const [saved, setSaved] = useState(false);
  const [failure, setFailure] = useState<{ message: string; conflict: boolean } | null>(null);
  const now = Date.now();
  const savedZone = confirmed?.time_zone;
  const savedChoice = savedZone ?? "UTC";
  const catalog = useMemo(() => [...new Set(["UTC", savedChoice, ...(Intl.supportedValuesOf?.("timeZone") ?? fallbackZones)])], [savedChoice]);
  const getOptions = useCallback((query: string) => timeZoneOptions(catalog, savedChoice, query, Date.now()), [catalog, savedChoice]);
  const value = draft?.value ?? savedZone ?? null;
  const offset = value && formatTimeZoneOffset(value, now);
  const unsupported = savedZone && formatTimeZoneOffset(savedZone, now) === null;
  const canSave = status === "ready" && confirmed && value && value !== savedZone && offset && !saving && !failure?.conflict;

  useEffect(() => {
    if (saving || status === "loading" || !restoreFocus.current) return;
    restoreFocus.current = false;
    if (document.activeElement === document.body) trigger.current?.focus();
  }, [saving, status]);

  const submit = async (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault();
    if (!canSave || !confirmed || !value || inFlight.current) return;
    inFlight.current = true;
    setSaving(true);
    setSaved(false);
    setFailure(null);
    try {
      await save(value, draft?.revision ?? confirmed.revision);
      setDraft(null);
      setSaved(true);
    } catch (error) {
      if (!isAuthInterruption(error)) {
        setFailure({
          message: resourceError(error, "Could not save the time zone."),
          conflict: error instanceof APIError && error.code === "revision_conflict",
        });
      }
    } finally {
      inFlight.current = false;
      restoreFocus.current = true;
      setSaving(false);
    }
  };

  const useSaved = () => {
    setDraft(null);
    setSaved(false);
    setFailure(null);
    restoreFocus.current = true;
    reload();
  };
  const message = failure?.message ?? (status === "unavailable"
    ? "Time zone settings are unavailable."
    : unsupported ? "This browser cannot display the saved time zone. Dates use UTC until you choose a supported zone."
    : refreshFailed ? "Could not refresh the time zone. Showing the last confirmed time zone." : "");
  const feedback = saving ? "Saving…" : status === "loading" ? "Loading…" : saved ? "Saved" : "";
  return (
    <section className="account-time-zone" aria-labelledby={id + "-display"}>
      <h3 id={id + "-display"}>Display</h3>
      <form aria-label="Time zone" onSubmit={submit}>
        <SettingsGroup>
          <SettingsRow className="account-time-zone-row" label="Time zone"
            hint="Used for dates and times across Pandbox." hintID={id + "-help"}
            detail={<span className="account-feedback" role="status" data-saved={saved || undefined}>{feedback}</span>}>
            <div className="account-time-zone-controls">
              <Select
                label="Time zone" searchLabel="Search time zones" optionsLabel="Time zones"
                describedBy={message ? `${id}-help ${id}-message` : id + "-help"}
                value={value} disabled={!confirmed || saving || status === "loading"} triggerRef={trigger}
                display={<span className="account-time-zone-current">
                  <span title={value ?? undefined}>{value ?? "Unavailable"}</span>
                  {value && <small>{offset || "Offset unavailable"}</small>}
                </span>}
                getOptions={getOptions}
                onChange={next => {
                  if (!confirmed) return;
                  setDraft({ value: next, revision: confirmed.revision });
                  setSaved(false);
                  if (!failure?.conflict) setFailure(null);
                }}
              />
              <Button appearance="compact" variant="secondary" type="submit" disabled={!canSave}>
                {saving ? "Saving…" : "Save"}
              </Button>
            </div>
          </SettingsRow>
          {message && <div className="account-time-zone-message">
            <p id={id + "-message"} role="alert">{message}</p>
            {(failure?.conflict || status === "unavailable") && (
              <Button appearance="compact" variant="secondary" type="button" onClick={useSaved}>
                {failure?.conflict ? "Use saved time zone" : "Retry"}
              </Button>
            )}
          </div>}
        </SettingsGroup>
      </form>
    </section>
  );
}
