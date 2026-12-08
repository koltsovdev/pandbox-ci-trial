import { Button } from "../../ui/Button";
import { Checkbox } from "../../ui/Checkbox";
import { Field } from "../../ui/Field";
import { Input } from "../../ui/Input";
import { NumberField } from "../../ui/NumberField";
import { useEffect, useRef, useState } from "react";
import { api, APIError, type IntegrationStatus, type ClaudeContextSettings } from "../../api";
import { isAuthInterruption } from "./authOutcome";
import { ServiceConnection } from "../integrations/ServiceConnection";

// The managed context policy bounds, defined once for the web component.
const thresholdBounds = {min: 100000, max: 1000000, step: 1000};
const defaultContextSettings: ClaudeContextSettings = {auto_compact: true, threshold: 400000, percentage_base: "threshold"};
const validThreshold = (value: number) => Number.isInteger(value) && value >= thresholdBounds.min && value <= thresholdBounds.max;
const settingsKey = (value: ClaudeContextSettings) => JSON.stringify([value.auto_compact, value.threshold, value.percentage_base]);

// Integration projections arrive as new objects on every status update; only a
// change of the saved values may replace the form, and never unsaved edits.
function useContextSettingsForm(saved: ClaudeContextSettings | undefined) {
  const [settings, setSettings] = useState<ClaudeContextSettings>(saved ?? defaultContextSettings);
  const baseline = useRef(settingsKey(saved ?? defaultContextSettings));
  const savedKey = saved ? settingsKey(saved) : "";
  useEffect(() => {
    if (!saved || savedKey === baseline.current) return;
    const previous = baseline.current;
    baseline.current = savedKey;
    setSettings(current => settingsKey(current) === previous ? saved : current);
  }, [savedKey]);
  return [settings, setSettings] as const;
}

export function ClaudeConnection({
  status,
  onChanged,
}: {
  status: IntegrationStatus;
  onChanged: () => Promise<void>;
}) {
  const [token, setToken] = useState(""),
    [busy, setBusy] = useState(false),
    [error, setError] = useState("");
  const connection = status.claude_connection;
  const credentialsSaved = Boolean(connection && connection.state !== "not_connected");
  const [disconnecting, setDisconnecting] = useState(false);
  const [disconnectError, setDisconnectError] = useState("");
  const [settings, setSettings] = useContextSettingsForm(connection?.context_settings);
  async function saveContext() {
    setBusy(true); setError("");
    try { await api.setClaudeContext(settings); await onChanged(); }
    catch (failure) {
      if (!(failure instanceof APIError && failure.status === 503 && failure.code === "delivery_pending")) setError("Could not save context settings. Try again.");
      else {
        setError("Context settings saved. Delivery is pending and retries automatically.");
        await onChanged().catch(() => {});
      }
    }
    finally { setBusy(false); }
  }
  const canManage = Boolean(connection?.check_running) || credentialsSaved;
  const label = connection?.check_running ? "Checking…" :
    (
      {
        saved: "Token saved and delivered",
        publishing: "Delivering token…",
        publication_failed: "Token delivery failed — retrying automatically",
        verified: "Connected",
        check_failed: "Could not check connection",
        reconnect_required: "Token rejected",
        not_connected: "Not connected",
      } as Record<string, string>
    )[connection?.state ?? "not_connected"] ?? "Token saved";
  async function check() {
    setBusy(true); setError("");
    try { await api.checkClaudeConnection(); await onChanged(); }
    catch { setError("Could not start the connection check. Try again."); }
    finally { setBusy(false); }
  }
  async function save() {
    setBusy(true);
    setError("");
    try {
      await api.connectClaude(token);
      setToken("");
      await onChanged();
    } catch {
      setError("Could not update Claude connection. Try again.");
    } finally {
      setBusy(false);
    }
  }
  async function disconnect() {
    setBusy(true);
    setDisconnecting(true);
    setError("");
    setDisconnectError("");
    try {
      await api.disconnectIntegration("claude");
      await onChanged();
    } catch (reason) {
      if (!isAuthInterruption(reason)) {
        await onChanged().catch(() => {});
        setDisconnectError("Could not confirm that Claude was disconnected. Check the status and try again.");
      }
    } finally {
      setDisconnecting(false);
      setBusy(false);
    }
  }
  return (
    <ServiceConnection
      provider="claude"
      status={label}
      action={canManage ? "Manage" : "Connect"}
      canEditIcon={canManage}
      busy={busy}
      savedCredential={credentialsSaved ? {
        detail: "Restart existing Claude processes after disconnecting the token.",
        lastContact: connection?.checked_at ? { label: "Last checked", value: connection.checked_at } : undefined,
        onDisconnect: () => void disconnect(),
        disabled: busy,
        disconnecting,
      } : undefined}
      tone={/failed|rejected|could not/i.test(label) ? "alert" : label.endsWith("…") ? "pending" : label === "Connected" ? "connected" : "neutral"}
    >
      {(credentialsSaved || connection?.check_running) && <small>Check connection sends one short request to Sonnet using your subscription.</small>}
      {connection?.check_running ? <p role="status">Checking… {connection.check_stage === "prepare" ? "Preparing a temporary sandbox" : "Waiting for Claude"}. Usually takes 15–20 seconds.</p> : null}
      {connection?.state === "check_failed" || connection?.state === "publication_failed" ? <p role="status">{claudeConnectionReason(connection.reason)}</p> : null}
      {connection?.state === "reconnect_required" && <p>Disconnect before entering a new subscription token.</p>}
      {connection?.diagnostic ? <small>Could not read recent authorization failures; this does not mean the token is invalid.</small> : null}
      {connection?.published ? <Button variant="secondary" disabled={busy || connection.check_running} onClick={() => void check()}>Check connection</Button> : null}
      {credentialsSaved && disconnectError && <p role="alert">{disconnectError}</p>}
      {!credentialsSaved && <form onSubmit={event => {
        event.preventDefault();
        void save();
      }}>
        <p>Run <code>claude setup-token</code> on your computer and paste the subscription token here.</p>
        <Field label="Subscription token">
          <Input data-autofocus type="password" autoComplete="off" required value={token} disabled={busy}
            onChange={event => setToken(event.target.value)} />
        </Field>
        <Button type="submit" disabled={busy || !token.trim()}>Save token</Button>
      </form>}
      <form onSubmit={event => { event.preventDefault(); void saveContext(); }}>
        <h3>Context</h3>
        <Checkbox className="service-checkbox" label="Automatic compact threshold"
          checked={settings.auto_compact} disabled={busy}
          onChange={event => setSettings({...settings, auto_compact: event.target.checked})} />
        <Field label="Threshold (tokens)">
          <NumberField min={thresholdBounds.min} max={thresholdBounds.max} step={thresholdBounds.step} required disabled={busy || !settings.auto_compact}
            value={settings.threshold} onChange={event => setSettings({...settings, threshold: event.target.valueAsNumber})} />
        </Field>
        <small>{settings.auto_compact ? "Effective threshold is the smaller of this value and the model's context window." : "Claude Code uses its default compact behavior. Context percentage uses the model window."}</small>
        <fieldset className="service-context-mode" disabled={busy || !settings.auto_compact}>
          <legend>Context percentage based on</legend>
          <div className="design-permission-options">
            {([
              ["threshold", "Compact threshold"],
              ["window", "Model context window"],
            ] as const).map(([value, title]) => (
              <label key={value} className="design-permission-option">
                <input type="radio" name="context-percentage-base" value={value}
                  checked={(settings.auto_compact ? settings.percentage_base : "window") === value}
                  onChange={() => setSettings({ ...settings, percentage_base: value })} />
                <span className="design-permission-check" aria-hidden="true">✓</span>
                <strong>{title}</strong>
              </label>
            ))}
          </div>
        </fieldset>
        <small>Applies on the next Claude launch, or the next turn in a headless conversation. In the terminal, /autocompact can override this setting.</small>
        <Button type="submit" disabled={busy || !validThreshold(settings.threshold)}>Save context settings</Button>
      </form>
      {error ? <p role="alert">{error}</p> : null}
    </ServiceConnection>
  );
}

export function claudeConnectionReason(reason?: string) {
 const reasons: Record<string,string> = {
 publication_failed: "Could not deliver the token to sandboxes. Delivery will retry automatically.",
 default_preparing: "The Default environment is still preparing. Try again when it is ready.",
 default_unavailable: "The Default environment could not be read. Try again.",
 default_missing_claude: "Prepare the Default environment with Claude Code before checking.",
 sandbox_capacity: "There is no room for a temporary sandbox. Free a slot and try again.",
 sandbox_creation_failed: "The temporary sandbox could not be created.",
 sandbox_preparation_failed: "The temporary sandbox could not be prepared.",
 sandbox_timeout: "The temporary sandbox did not become ready in time.",
 sandbox_unavailable: "The temporary sandbox became unavailable.",
 rate_limited: "The subscription usage limit was reached. Try again later.",
 network_error: "Could not reach Claude. Try again later.",
 check_timeout: "Claude did not answer before the timeout.",
 check_interrupted: "The check was interrupted. You can start it again.",
 token_replaced: "The token changed during the check. Check the new token.",
 settings_changed: "Context settings changed during the check. Start the check again.",
 runtime_failed: "The check command could not run. See the connection operation logs.",
 provider_error: "Claude could not complete the request. This does not prove the token is invalid.",
 invalid_response: "Claude returned an unexpected response.",
 invalid_check_response: "The check returned an unexpected response.",
 cli_unavailable: "Claude Code could not be started.",
 check_state_failed: "The check progress could not be saved.",
 };
 if (reason?.startsWith("publication_")) return `Could not deliver the token (${reason}). Delivery will retry automatically.`;
 return reasons[reason ?? ""] ?? "The check could not finish. Try again.";
}
