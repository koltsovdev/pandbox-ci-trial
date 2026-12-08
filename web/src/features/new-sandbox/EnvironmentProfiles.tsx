import { useAPIConnectionList } from "../api-connections/useAPIConnectionList";
import {PreparationStatus, releaseLabel, ReleaseStatus} from "./PreparationStatus";
import { useState, type MouseEventHandler } from "react";
import type { EnvironmentProfile, PreparationQueue } from "../../api";
import { composition } from "./components";
import {
  EnvironmentSummary,
  ProfileEditor,
  startEditor,
  type Editor,
} from "./ProfileEditor";
import { useEnvironmentProfiles } from "./useEnvironmentProfiles";
export function ProfileCards({
  profiles,
  selected,
  onSelect,
  onCreate,
  onEdit,
  onRetry,
  queue,
  statusID,
}: {
  profiles: EnvironmentProfile[];
  selected?: EnvironmentProfile;
  onSelect: (profile: EnvironmentProfile) => void;
  onCreate: MouseEventHandler<HTMLButtonElement>;
  onEdit: MouseEventHandler<HTMLButtonElement>;
  onRetry: () => void;
  queue?: PreparationQueue;
  statusID?: string;
}) {
  const [all, setAll] = useState(false),
    [query, setQuery] = useState(""),
    [details, setDetails] = useState(false);
  const normalize = (text: string) => text.trim().toLowerCase();
  let items = all
    ? [...profiles]
        .sort((a, b) => a.name.localeCompare(b.name))
        .filter((item) =>
          normalize(item.name + " " + composition(item.definition)).includes(
            normalize(query),
          ),
        )
    : profiles.slice(0, 2);
  if (!all && selected && !items.some((item) => item.id === selected.id))
    items = [items[0], selected].filter(Boolean);
  // Manual Retry follows the server's can_retry, also while an older release is
  // admitted and only the candidate failed.
  const retry = selected?.preparation?.can_retry ? (
    <button type="button" className="design-link" onClick={onRetry}>
      Retry
    </button>
  ) : null;
  return (
    <section className="design-section" data-testid="environment-profiles">
      <div className="design-section-heading">
        <h2>Environment</h2>
        <button
          type="button"
          className="design-link"
          hidden={profiles.length <= 2}
          onClick={() => setAll(!all)}
        >
          {all ? "Recent profiles" : `All profiles (${profiles.length})`}
        </button>
      </div>
      <div className="design-profile-search" hidden={!all}>
        <input
          type="search"
          aria-label="Search profiles"
          placeholder="Search profiles…"
          value={query}
          onChange={(event) => setQuery(event.target.value)}
        />
      </div>
      <div
        className="design-profile-grid"
        role="radiogroup"
        aria-label="Environment profile"
      >
        {items.map((item, i) => (
          <button
            type="button"
            key={item.id}
            className="design-profile-card"
            role="radio"
            aria-checked={item.id === selected?.id}
            aria-label={item.name}
            tabIndex={
              item.id === selected?.id ||
              (!items.some((p) => p.id === selected?.id) && i === 0)
                ? 0
                : -1
            }
            onClick={() => onSelect(item)}
            onKeyDown={(event) => {
              if (
                ["ArrowRight", "ArrowLeft", "ArrowDown", "ArrowUp"].includes(
                  event.key,
                )
              ) {
                event.preventDefault();
                const next =
                  items[
                    (i +
                      (["ArrowRight", "ArrowDown"].includes(event.key)
                        ? 1
                        : items.length - 1)) %
                      items.length
                  ];
                onSelect(next);
                const group = event.currentTarget.parentElement;
                requestAnimationFrame(() =>
                  group
                    ?.querySelector<HTMLElement>('[aria-checked="true"]')
                    ?.focus(),
                );
              }
            }}
          >
            <span className="design-card-top">
              <strong>{item.name}</strong>
              <span className="design-card-check" aria-hidden="true">
                ✓
              </span>
            </span>
            <span className="design-card-composition">
              {composition(item.definition)}
            </span>
            {item.status !== "ready" && <span className="design-card-status">Not ready</span>}
          </button>
        ))}
        {!items.length && <p className="design-hint">No matching profiles.</p>}
      </div>
      <div className="design-profile-actions">
        <button type="button" className="design-link" onClick={onCreate}>
          + Create profile
        </button>
        <span className="design-selected-actions">
          <button
            type="button"
            className="design-link"
            aria-expanded={details}
            onClick={() => setDetails(!details)}
          >
            Details
          </button>
          <button
            type="button"
            className="design-link"
            hidden={!selected || selected.id === "default"}
            onClick={onEdit}
          >
            Edit
          </button>
        </span>
      </div>
      <div className="design-profile-details" hidden={!details}>
        {selected && (
          <EnvironmentSummary
            definition={selected.definition}
            resolution={selected.ready ?? selected.desired}
          />
        )}
      </div>
      {selected?.status === "ready" && (releaseLabel(selected) || retry) && (
        <div className="design-profile-release">
          <ReleaseStatus profile={selected} />
          {retry}
        </div>
      )}
      <div
        className="design-profile-status"
        data-status={selected?.status}

        hidden={!selected || selected.status === "ready"}
      >
        {selected&&<PreparationStatus profile={selected} queue={queue} id={statusID}/>}
        {selected?.status !== "ready" && retry}
      </div>
    </section>
  );
}
export function EnvironmentProfiles({
  opened,
  selectedID,
  onSelect,
}: {
  opened: boolean;
  selectedID: string;
  onSelect: (profile: EnvironmentProfile | null) => void;
}) {
  const connectionList = useAPIConnectionList(opened);
  const data = useEnvironmentProfiles(opened, selectedID, onSelect);
  const [editor, setEditor] = useState<Editor | null>(null),
    [saving, setSaving] = useState(false);
  return (
    <>
      {data.error && <p role="alert">{data.error}</p>}
      {editor ? (
        <>
          <button type="button" disabled={saving} onClick={() => setEditor(null)}>
            Back to New sandbox
          </button>
          <ProfileEditor connectionList={connectionList}
            key={editor.base ? `${editor.base.id}:${editor.base.revision}` : "create"}
            editor={editor}
            onChange={setEditor}
            saving={saving}
            current={data.profiles.find(profile => profile.id === editor.base?.id)}
            onReload={() => {
              const current = data.profiles.find(profile => profile.id === editor.base?.id);
              if (current) { setEditor(startEditor(current, true)); data.setError(""); }
            }}
            onDeletingChange={setSaving}
            onDelete={base => data.archive(base).then(() => setEditor(null))}
            onDiscardCandidate={base => {
              setSaving(true);
              void data.discardCandidate(base).then(() => setEditor(null)).catch(() => {}).finally(() => setSaving(false));
            }}
            onSave={() => {
              setSaving(true);
              void data
                .saveEditor(editor, connectionList, setEditor)
                .then(() => setEditor(null))
                .catch(() => {})
                .finally(() => setSaving(false));
            }}
          />
        </>
      ) : (
        <ProfileCards
          profiles={data.profiles}
          queue={data.queue}
          selected={data.selected}
          onSelect={data.select}
          onCreate={() => setEditor(startEditor(data.selected))}
          onEdit={() => setEditor(startEditor(data.selected, true))}
          onRetry={() => void data.retry()}
        />
      )}
    </>
  );
}
