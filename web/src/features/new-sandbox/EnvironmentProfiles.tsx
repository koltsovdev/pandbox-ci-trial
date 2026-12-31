import { useAPIConnectionList } from "../api-connections/useAPIConnectionList";
import {preparationFailed, PreparationHelp, preparationReason, PreparationStatus, releaseLabel, ReleaseStatus} from "./PreparationStatus";
import { useLayoutEffect, useRef, useState, type Ref } from "react";
import type { EnvironmentProfile, PreparationQueue } from "../../api";
import { Select } from "../../ui/Select";
import { composition } from "./components";
import {
  ProfileEditor,
  startEditor,
  type Editor,
} from "./ProfileEditor";
import { useEnvironmentProfiles } from "./useEnvironmentProfiles";
import { profileListOrder } from "./profileOrdering";

// A longer list gets a search field.
const unsearchedProfiles = 6;

export function useProfileEditor(selected?: EnvironmentProfile) {
  const [editor, setEditor] = useState<Editor | null>(null);
  const triggerRef = useRef<HTMLButtonElement>(null);
  const returning = useRef(false);
  const open = (profile?: EnvironmentProfile) => {
    returning.current = true;
    setEditor(profile ? startEditor(profile, true) : startEditor(selected));
  };
  // The list closes when the editor opens, so focus returns to its trigger.
  const restoreFocus = () => {
    if (editor || !returning.current) return;
    returning.current = false;
    triggerRef.current?.focus();
  };
  return { editor, setEditor, restoreFocus, listActions: { triggerRef, onCreate: () => open(), onEdit: open } };
}

export function EnvironmentSelect({
  profiles,
  selected,
  onSelect,
  triggerRef,
  onCreate,
  onEdit,
  onRetry,
  queue,
  statusID,
}: {
  profiles: EnvironmentProfile[];
  selected?: EnvironmentProfile;
  onSelect: (profile: EnvironmentProfile) => void;
  triggerRef?: Ref<HTMLButtonElement>;
  onCreate: () => void;
  onEdit: (profile: EnvironmentProfile) => void;
  onRetry: () => void;
  queue?: PreparationQueue;
  statusID?: string;
}) {
  const normalize = (text: string) => text.trim().toLowerCase();
  const withProfile = (action: (profile: EnvironmentProfile) => void) => (id: string) => {
    const profile = profiles.find(item => item.id === id);
    if (profile) action(profile);
  };
  const getOptions = (query: string) => {
    const found = profileListOrder(profiles).filter(item =>
      normalize(item.name + " " + composition(item.definition)).includes(normalize(query)));
    return {
      groups: [{ options: found.map(item => ({
        value: item.id, title: item.name, description: composition(item.definition),
        meta: item.status === "ready" ? undefined : "Not ready",
      })) }],
      message: found.length ? undefined : "No matching profiles.",
    };
  };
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
      <h2>Environment</h2>
      <Select label="Environment" optionsLabel="Environment profiles" triggerRef={triggerRef}
        searchLabel={profiles.length > unsearchedProfiles ? "Search profiles" : undefined}
        value={selected?.id ?? null} display={selected?.name ?? "Choose an environment"}
        getOptions={getOptions} onChange={withProfile(onSelect)}
        optionAction={{ label: "Edit", name: option => `Edit profile ${option.title}`, onAction: withProfile(onEdit) }}
        footerAction={{ label: "+ Create profile", onAction: onCreate }} />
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
  const { editor, setEditor, restoreFocus, listActions } = useProfileEditor(data.selected);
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
        <EnvironmentSelect
          profiles={data.profiles}
          queue={data.queue}
          selected={data.selected}
          onSelect={data.select}
          {...listActions}
          onRetry={() => void data.retry()}
        />
      </div>
    </>
  );
}
