import { Button } from "../../ui/Button";
import { Checkbox } from "../../ui/Checkbox";
import { DialogActions } from "../../ui/DialogActions";
import { Field } from "../../ui/Field";
import { formatNumber } from "../../ui/formatNumber";
import { SavedCredential } from "../../ui/SavedCredential";
import { Input } from "../../ui/Input";
import { useRef, useState } from "react";
import { api, APIError, type APIConnection, type EnvironmentProfile, type APIConnectionInput } from "../../api";
import { IntegrationDialog } from "../integrations/IntegrationDialog";
import { isAuthInterruption, resourceError } from "../auth/authOutcome";
import { useAccess, useProtectedRead } from "../auth/useProtectedRead";
import "./api-connections.css";

const documentationLimit = 32 * 1024;
const connectionStates = {
  connected: "Connected",
  disconnected: "Disconnected",
  connected_with_error: "Connected with an error",
};
const connectionProblems: Record<string, string> = {
  credential_unreadable: "Pandbox could not read the saved token.",
  destination_denied: "The service destination is blocked by the relay policy.",
  upstream_authentication_failed: "The service rejected authorization for a recent request.",
  upstream_rate_limited: "The service rate-limited a recent request.",
  upstream_request_failed: "A recent request to the service failed.",
  upstream_unavailable: "The service returned a server error.",
};

function ConnectionStatus({ connection }: { connection: APIConnection }) {
  const state = connection.state ?? (connection.token_configured ? "connected" : "disconnected");
  const detail = connection.problem && connectionProblems[connection.problem];
  return <>
    <span className="api-connection-status" data-state={state}>{connectionStates[state]}</span>
    {detail && <small className="api-connection-problem">{detail}</small>}
  </>;
}
export function APIConnectionsPanel() {
  const [connections, setConnections] = useState<APIConnection[]>([]);
  const [profiles, setProfiles] = useState<EnvironmentProfile[]>([]);
  const [loaded, setLoaded] = useState(false);
  const [selected, setSelected] = useState<string[]>([]);
  const [initialSelection, setInitialSelection] = useState<string[]>([]);
  const [draft, setDraft] = useState<APIConnectionInput | null>(null);
  const [editing, setEditing] = useState<APIConnection | null>(null);
  const [error, setError] = useState("");
  const [saving, setSaving] = useState(false);
  const [confirmation, setConfirmation] = useState<"disconnect" | "delete" | null>(null);
  const [expanded, setExpanded] = useState<string[]>([]);
  const sequence = useRef(0);
  const suspended = useAccess().phase !== "ready";
  const setConnectionDraft = (connection: APIConnection | null, availableProfiles: EnvironmentProfile[]) => {
    setEditing(connection);
    setDraft({ name: connection?.name ?? "", base_url: connection?.base_url ?? "", documentation: connection?.documentation ?? "", token: "" });
    const ids = connection ? availableProfiles.filter(p => p.api_connection_ids?.includes(connection.id)).map(p => p.id) : [];
    setSelected(ids); setInitialSelection(ids);
  };
  const refresh = async (signal?: AbortSignal, rebase = false) => {
    const observed = ++sequence.current;
    try {
      const [result, snapshot] = await Promise.all([api.apiConnections(signal), api.environmentProfiles(signal)]);
      if (observed !== sequence.current || signal?.aborted) return;
      const records = result.api_connections ?? [];
      const availableProfiles = snapshot.profiles ?? [];
      setConnections(records); setProfiles(availableProfiles); setLoaded(true);
      if (rebase) {
        setError("");
        if (editing) {
          const current = records.find(c => c.id === editing.id);
          if (current) setConnectionDraft(current, availableProfiles);
          else { setDraft(null); setEditing(null); }
        }
      }
    } catch (reason) { if (observed === sequence.current && !signal?.aborted) setError(resourceError(reason)); }
  };
  useProtectedRead(() => { const controller = new AbortController(); void refresh(controller.signal); return () => controller.abort(); }, []);
  const edit = (connection: APIConnection | null) => {
    setConfirmation(null); setError(""); setConnectionDraft(connection, profiles);
  };
  const mutate = async (operation: () => Promise<void>) => {
    setSaving(true); setError("");
    try { await operation(); }
    catch (reason) {
      // A bulk save may have committed a connection and some assignments.
      // Re-read authoritative state; never replay a create blindly.
      await refresh();
      if (reason instanceof APIError && reason.code === "api_assignment_failed") {
        setExpanded([]); setDraft(null); setEditing(null);
      }
      setError(resourceError(reason));
    } finally { setSaving(false); }
  };
  const save = () => {
    if (!draft) return;
    const profileChanges = profiles.filter(p => selected.includes(p.id) !== initialSelection.includes(p.id))
      .map(p => ({profile_id: p.id, selected: selected.includes(p.id)}));
    const membership = editing ? (profileChanges.length ? {profile_changes: profileChanges} : {}) : {profile_ids: selected};
    const input = { ...draft, ...membership, token: editing?.token_configured ? undefined : draft.token || undefined, expected_revision: editing?.revision };
    void mutate(async () => {
      const result = await api.saveAPIConnection(editing?.id, input);
      sequence.current++;
      setConnections(current => [...current.filter(c => c.id !== result.api_connection.id), result.api_connection]);
      setExpanded(current => current.includes(result.api_connection.id) ? current : [...current, result.api_connection.id]);
      setDraft(null); setEditing(null);
      await refresh();
    });
  };
  const documentationBytes = new TextEncoder().encode(draft?.documentation ?? "").length;
  const blocked = saving || suspended;
  const oversized = documentationBytes > documentationLimit;
  const allProfiles = profiles.length > 0 && profiles.every(profile => selected.includes(profile.id));
  const someProfiles = !allProfiles && profiles.some(profile => selected.includes(profile.id));
  const closeEditor = () => { setDraft(null); setEditing(null); setError(""); };
  const keepConnection = () => setConfirmation(null);
  const failure = error && (
    <p role="alert">{error}{" "}
      <Button type="button" variant="secondary" className="secondary" disabled={blocked} onClick={() => void refresh(undefined, true)}>Reload connections</Button>
    </p>
  );
  const disconnect = (connection: APIConnection) => void mutate(async () => {
    let current: APIConnection;
    try {
      const result = await api.disconnectAPIConnection(connection);
      current = result.api_connection;
    } catch (reason) {
      if (isAuthInterruption(reason)) throw reason;
      const list = await api.apiConnections().catch(() => null);
      const observed = list?.api_connections.find(item => item.id === connection.id);
      if (!observed || observed.token_configured) throw reason;
      current = observed;
    }
    sequence.current++;
    setConnections(records => records.map(item => item.id === current.id ? current : item));
    if (current.revision > connection.revision + 1) setConnectionDraft(current, profiles);
    else setEditing(current);
    setConfirmation(null);
  });
  const disconnecting = confirmation === "disconnect";
  const currentStatus = editing && (connections.find(item => item.id === editing.id && item.revision === editing.revision) ?? editing);
  const remove = (connection: APIConnection) => void mutate(async () => {
    await api.deleteAPIConnection(connection);
    sequence.current++;
    setConnections(current => current.filter(value => value.id !== connection.id));
    setExpanded(current => current.filter(id => id !== connection.id));
    setConfirmation(null);
    closeEditor();
  });

  return (
    <section className="api-connections-design" aria-label="API connections">
      <header className="api-connections-heading">
        <div>
          <h2>API connections</h2>
          <p>Make saved endpoints available to new sandboxes through profiles.</p>
        </div>
        <Button type="button" variant="secondary" className="api-connection-add" disabled={blocked || !loaded} onClick={() => edit(null)}>Add API connection</Button>
      </header>
      {!draft && failure}
      {connections.length ? (
        <div className="api-connection-list">
          {connections.map(connection => {
            const open = expanded.includes(connection.id);
            const detailsID = `details-${connection.id}`;
            const endpointID = `endpoint-${connection.id}`;
            const assigned = profiles.filter(profile => profile.api_connection_ids?.includes(connection.id));
            return (
              <article className="api-connection-row" key={connection.id} aria-label={connection.name}>
                <h3>
                  <Button type="button" variant="secondary" className="api-connection-summary" aria-label={connection.name} aria-describedby={endpointID} aria-expanded={open} aria-controls={detailsID} onClick={() =>
                    setExpanded(current => open ? current.filter(id => id !== connection.id) : [...current, connection.id])
                  }>
                    <span className="api-connection-name">{connection.name}</span>
                    <span className="api-connection-endpoint" id={endpointID}>{connection.base_url}</span>
                  </Button>
                </h3>
                {open && (
                  <div className="api-connection-details" id={detailsID}>
                    <dl>
                      {connection.documentation && <div><dt>Description</dt><dd>{connection.documentation}</dd></div>}
                      <div><dt>Profiles</dt><dd className="api-connection-profiles">
                        {assigned.length ? assigned.map(profile => <span key={profile.id}>{profile.name}</span>) : "No profiles assigned"}
                      </dd></div>
                      <div><dt>Connection ID</dt><dd className="api-connection-id">{connection.id}</dd></div>
                      <div><dt>Status</dt><dd><ConnectionStatus connection={connection} /></dd></div>
                    </dl>
                    <Button type="button" variant="link" className="design-link" disabled={blocked} onClick={() => { edit(connection); void refresh(); }}>Edit</Button>
                  </div>
                )}
              </article>
            );
          })}
        </div>
      ) : !error && (loaded
        ? <p className="api-connection-empty">No API connections configured.</p>
        : <p className="api-connection-empty" role="status">Loading API connections…</p>)}
      <IntegrationDialog opened={!suspended && Boolean(draft) && !confirmation} busy={saving} onCancel={closeEditor} closeOnClickOutside={false} title={editing ? "Edit API connection" : "Add API connection"} className="api-connection-dialog">
        {draft && (
          <form className="api-connection-form" aria-busy={saving} onSubmit={event => {
            event.preventDefault();
            if (!blocked && loaded && !oversized) save();
          }}>
            <Field label="Name">
              <Input data-autofocus required maxLength={80} value={draft.name} disabled={blocked} onChange={event => setDraft({ ...draft, name: event.target.value })} />
            </Field>
            <Field label="Service URL">
              <Input required type="url" placeholder="https://service.example/api/" maxLength={2048} value={draft.base_url} disabled={blocked} onChange={event => setDraft({ ...draft, base_url: event.target.value })} />
            </Field>
            {currentStatus && <div className="api-connection-credential">
              <ConnectionStatus connection={currentStatus} />
              {currentStatus.token_configured && <SavedCredential disabled={blocked} onDisconnect={() => {
                setError("");
                setConfirmation("disconnect");
              }} />}
            </div>}
            {!editing?.token_configured && <div className="form-field">
              <label className="form-field-label" htmlFor="api-connection-token">Token</label>
              <Input id="api-connection-token" type="password" autoComplete="new-password" aria-describedby="api-connection-token-hint"
                required={!editing} maxLength={4096} value={draft.token ?? ""} disabled={blocked}
                onChange={event => setDraft({ ...draft, token: event.target.value })} />
              <small className="form-field-hint" id="api-connection-token-hint">{editing
                ? "Save a new token to reconnect this endpoint. The token stays encrypted on the Manager."
                : "The token stays encrypted on the Manager."}</small>
            </div>}
            <Field label="Description">
              <textarea className="form-field-control" rows={4} aria-invalid={oversized} aria-describedby={oversized ? "api-description-count api-description-error" : "api-description-count"} value={draft.documentation} disabled={blocked} onChange={event => setDraft({ ...draft, documentation: event.target.value })} />
            </Field>
            <p role="status" id="api-description-count">{formatNumber(documentationBytes)} / {formatNumber(documentationLimit)} bytes</p>
            {oversized && <p role="alert" id="api-description-error">Description must be at most 32 KiB.</p>}
            <fieldset disabled={blocked || !loaded}>
              <legend>Profiles</legend>
              <Checkbox label="All profiles" checked={allProfiles} indeterminate={someProfiles}
                onChange={event => setSelected(event.target.checked ? profiles.map(profile => profile.id) : [])} />
              {profiles.map(profile => (
                <Checkbox key={profile.id} label={profile.name} checked={selected.includes(profile.id)} onChange={event =>
                  setSelected(current => event.target.checked ? [...current, profile.id] : current.filter(id => id !== profile.id))
                } />
              ))}
              {!profiles.length && <p>No profiles available.</p>}
            </fieldset>
            {failure}
            <DialogActions className="api-actions">
              <Button type="button" variant="link" className="design-link" disabled={saving} onClick={closeEditor}>Cancel</Button>
              <Button type="submit" className="design-primary" disabled={blocked || !loaded || oversized}>{saving ? "Saving…" : "Save connection"}</Button>
            </DialogActions>
            {editing && <Button type="button" variant="link" className="design-link api-connection-delete" disabled={blocked} onClick={() => { setError(""); setConfirmation("delete"); }}>Delete connection</Button>}
          </form>
        )}
      </IntegrationDialog>
      <IntegrationDialog opened={!suspended && Boolean(confirmation && editing)} busy={saving} onCancel={keepConnection}
        title={disconnecting ? "Disconnect API connection?" : "Delete API connection"} className="api-connection-dialog">
        {editing && (
          <>
            <p className="api-connection-delete-message">{disconnecting
              ? <>Remove the saved token for {editing.name}? The endpoint, connection ID, and profile assignments stay. Sandboxes can send requests again after you save a new token.</>
              : <>Delete {editing.name}? Sandboxes will lose access for new requests.</>}</p>
            {failure}
            <DialogActions className="api-actions">
              <Button type="button" variant="link" className="design-link" data-autofocus disabled={saving} onClick={keepConnection}>Cancel</Button>
              <Button type="button" variant="danger" className="danger" disabled={blocked} onClick={() => disconnecting ? disconnect(editing) : remove(editing)}>
                {disconnecting ? saving ? "Disconnecting…" : "Disconnect" : saving ? "Deleting…" : "Delete connection"}</Button>
            </DialogActions>
          </>
        )}
      </IntegrationDialog>
    </section>
  );
}
