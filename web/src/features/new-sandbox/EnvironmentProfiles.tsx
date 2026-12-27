import { useAPIConnectionList } from "../api-connections/useAPIConnectionList";
import {preparationFailed, PreparationHelp, preparationReason, PreparationStatus, releaseLabel, ReleaseStatus} from "./PreparationStatus";
import { IconPencil } from "@tabler/icons-react";
import { useId, useLayoutEffect, useRef, useState, type Ref } from "react";
import type { EnvironmentProfile, PreparationQueue } from "../../api";
import { technicalText } from "../../ui/Input";
import { composition } from "./components";
import {
  ProfileEditor,
  startEditor,
  type Editor,
} from "./ProfileEditor";
import { useEnvironmentProfiles } from "./useEnvironmentProfiles";
import { profileListOrder } from "./profileOrdering";

export function useProfileCardEditor(selected?: EnvironmentProfile) {
  const [editor, setEditor] = useState<Editor | null>(null);
  const opener = useRef<HTMLButtonElement>(null);
  const createRef = useRef<HTMLButtonElement>(null);
  const open = (button: HTMLButtonElement, profile?: EnvironmentProfile) => {
    opener.current = button;
    setEditor(profile ? startEditor(profile, true) : startEditor(selected));
  };
  const restoreFocus = () => {
    if (editor || !opener.current) return;
    const target = opener.current.isConnected ? opener.current : createRef.current;
    opener.current = null;
    target?.focus();
  };
  return { editor, setEditor, restoreFocus, cardActions: { createRef, onCreate: open, onEdit: open } };
}

export function ProfileCards({
  profiles,
  selected,
  onSelect,
  createRef,
  onCreate,
  onEdit,
  onRetry,
  queue,
  statusID,
}: {
  profiles: EnvironmentProfile[];
  selected?: EnvironmentProfile;
  onSelect: (profile: EnvironmentProfile) => void;
  createRef?: Ref<HTMLButtonElement>;
  onCreate: (button: HTMLButtonElement) => void;
  onEdit: (button: HTMLButtonElement, profile: EnvironmentProfile) => void;
  onRetry: () => void;
  queue?: PreparationQueue;
  statusID?: string;
}) {
  // The card's aria-label names the profile, so the mark is its description.
  const systemMark = useId();
  const [all, setAll] = useState(false),
    [query, setQuery] = useState("");
  const normalize = (text: string) => text.trim().toLowerCase();
  const ordered = profileListOrder(profiles);
  let items = all
    ? ordered.filter((item) =>
        normalize(item.name + " " + composition(item.definition)).includes(
          normalize(query),
        ),
      )
    : ordered.slice(0, 2);
  if (!all && selected && !items.some((item) => item.id === selected.id))
    items = [items[0], selected].filter(Boolean);
  const selectionVisible = items.some(item => item.id === selected?.id);
  const collapsedPair = !all && items.length === 2;
  // A failed check of a ready profile shows its reason, also while Retry cools
  // down or a requested Retry is pending.
  const failedCheck = preparationFailed(selected?.preparation);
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
          {all ? "Show fewer" : `All profiles (${profiles.length})`}
        </button>
      </div>
      <div className="design-profile-search" hidden={!all}>
        <input
          {...technicalText}
          type="search"
          aria-label="Search profiles"
          placeholder="Search profiles…"
          value={query}
          onChange={(event) => setQuery(event.target.value)}
        />
      </div>
      <div
        className="design-profile-grid"
        data-layout={collapsedPair ? "pair" : undefined}
        role="radiogroup"
        aria-label="Environment profile"
      >
        {items.map((item, i) => (
          <div
            key={item.id}
            className={item.id === "default" ? "design-profile-card design-profile-system" : "design-profile-card"}
          >
            <div className="design-card-top">
              <span className="design-profile-name">
                <button
                  type="button"
                  className="design-profile-select"
                  role="radio"
                  aria-checked={item.id === selected?.id}
                  aria-label={item.name}
                  aria-describedby={item.id === "default" ? systemMark : undefined}
                  tabIndex={item.id === selected?.id || (!selectionVisible && i === 0) ? 0 : -1}
                  onClick={() => onSelect(item)}
                  onKeyDown={(event) => {
                    const forward = event.key === "ArrowRight" || event.key === "ArrowDown";
                    if (!forward && event.key !== "ArrowLeft" && event.key !== "ArrowUp") return;
                    event.preventDefault();
                    onSelect(items[(i + (forward ? 1 : -1) + items.length) % items.length]);
                    const group = event.currentTarget.closest('[role="radiogroup"]');
                    requestAnimationFrame(() => group?.querySelector<HTMLElement>('[aria-checked="true"]')?.focus());
                  }}
                >
                  <strong>{item.name}</strong>
                </button>
                <button
                  type="button"
                  className="design-profile-edit"
                  aria-label={`Edit profile ${item.name}`}
                  onClick={(event) => onEdit(event.currentTarget, item)}
                >
                  <IconPencil size={16} aria-hidden="true" />
                </button>
              </span>
              {item.id === "default" && <span id={systemMark} className="profile-system-mark">System</span>}
              <span className="design-card-check" aria-hidden="true">
                ✓
              </span>
            </div>
            <span className="design-card-composition">
              {composition(item.definition)}
            </span>
            {item.status !== "ready" && <span className="design-card-status">Not ready</span>}
          </div>
        ))}
        {!items.length && <p className="design-hint">No matching profiles.</p>}
      </div>
      <div className="design-profile-actions">
        <button type="button" ref={createRef} className="design-link" onClick={event => onCreate(event.currentTarget)}>
          + Create profile
        </button>
      </div>
      {selected?.status === "ready" && (releaseLabel(selected) || retry || failedCheck) && (
        <div className="design-profile-release">
          {releaseLabel(selected) ? <ReleaseStatus profile={selected} /> : <div>
            <p role="status">{preparationReason(selected.preparation) || "Environment preparation could not be completed"}</p>
            <PreparationHelp profile={selected} />
          </div>}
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
  const [saving, setSaving] = useState(false);
  const { editor, setEditor, restoreFocus, cardActions } = useProfileCardEditor(data.selected);
  useLayoutEffect(() => {
    if (opened && !editor) restoreFocus();
  }, [opened, editor]);
  return (
    <>
      {data.error && <p role="alert">{data.error}</p>}
      {editor && (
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
                .then(profile => {
                  data.select(profile);
                  setEditor(null);
                })
                .catch(() => {})
                .finally(() => setSaving(false));
            }}
          />
        </>
      )}
      <div hidden={!!editor}>
        <ProfileCards
          profiles={data.profiles}
          queue={data.queue}
          selected={data.selected}
          onSelect={data.select}
          {...cardActions}
          onRetry={() => void data.retry()}
        />
      </div>
    </>
  );
}
