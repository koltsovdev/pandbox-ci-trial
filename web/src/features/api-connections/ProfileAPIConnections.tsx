import type { APIConnection } from "../../api";
import { Button } from "../../ui/Button";
import { Checkbox } from "../../ui/Checkbox";
import type { useAPIConnectionList } from "./useAPIConnectionList";

export const maxProfileAPIConnections = 8;

export type APIConnectionList = ReturnType<typeof useAPIConnectionList>;

// Selection belongs to the profile editor and is submitted with its Save action.
export function ProfileAPIConnections({ name, selected, onChange, list, disabled }: {
  name: string; selected: string[]; onChange: (ids: string[]) => void;
  list: APIConnectionList; disabled: boolean;
}) {
  const ready = list.phase === "ready";
  const live = selected.filter(id => list.connections.some(c => c.id === id));
  const toggle = (connection: APIConnection, checked: boolean) => onChange(checked ? [...live, connection.id] : live.filter(id => id !== connection.id));
  return <section className="profile-api-connections" aria-label={`${name}: API connections`}>
    <h3>API connections</h3><p>Changes apply to new Sandboxes. Existing Sandboxes keep their assigned connections.</p>
    {list.connections.map(connection => <Checkbox key={connection.id} label={connection.name}
      checked={selected.includes(connection.id)} disabled={disabled || !ready || (!selected.includes(connection.id) && live.length >= maxProfileAPIConnections)}
      onChange={event => toggle(connection, event.target.checked)} />)}
    {selected.filter(id => !list.connections.some(c => c.id === id)).map(id => <p key={id}>{ready ? "Deleted connection (removed when saved)" : "Assigned connection"} ({id})</p>)}
    {list.phase === "loading" && <p aria-live="polite">Loading API connections…</p>}
    {list.phase === "failed" && <p role="alert">{list.error || "API connections could not be loaded."} <Button variant="secondary" disabled={disabled} onClick={list.reload}>Reload connections</Button></p>}
    {ready && !list.connections.length && <p>Add connections in Settings → Integrations → API connections.</p>}
  </section>;
}
