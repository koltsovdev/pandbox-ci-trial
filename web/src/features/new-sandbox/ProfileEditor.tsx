import { type APIConnectionList, ProfileAPIConnections } from "../api-connections/ProfileAPIConnections";
import { AGENT_KINDS } from "../../agents";
import { useAccess } from "../auth/useProtectedRead";
import { diagnoseConnection } from "../../connectionDiagnostics";
import { PreparationStatus } from "./PreparationStatus";
import { observeComponentCatalog } from "./componentCatalog";
import { useEffect, useId, useRef, useState, type ReactNode } from "react";
import { api, APIError } from "../../api";
import type {
  Component,
  EnvironmentDefinition,
  EnvironmentProfile,
  EnvironmentResolution,
} from "../../api";
import {
  changeComponent,
  components,
  metadata,
  profileComponentName,
} from "./components";
import { ComponentPicker, type Picker } from "./ComponentPicker";
import { Button } from "../../ui/Button";
import { DialogActions } from "../../ui/DialogActions";
import { DisclosureTrigger } from "../../ui/Disclosure";
import { Field } from "../../ui/Field";
import { Input } from "../../ui/Input";
export type Editor = {
  sourceID?: string;
  compact?: boolean;
  base: EnvironmentProfile | null;
  basedOn: string;
  name: string;
  definition: EnvironmentDefinition;
  initial: string;
  apiConnectionIDs: string[];
  resolution?: EnvironmentResolution;
  // Set once a create has saved the profile and only its connections remain.
  created?: boolean;
};
export function startEditor(
  profile: EnvironmentProfile | undefined,
  edit = false,
): Editor {
  // Editing continues from a pending candidate; a new profile copies the live one.
  const definition: EnvironmentDefinition = structuredClone(
    (edit ? profile?.candidate?.definition : undefined) ?? profile?.definition ?? {
      tools: [
        { id: AGENT_KINDS[0], selector: { kind: "latest" } },
        { id: "gitlab-cli", selector: { kind: "latest" } },
      ],
      services: [],
    },
  );
  definition.componentOrder = components(definition).map((item) => item.key);
  const name = edit ? profile!.name : "";
  const apiConnectionIDs = edit ? [...(profile?.api_connection_ids ?? [])] : [];
  return {
    sourceID: profile?.id,
    compact: profile?.compact,
    base: edit ? structuredClone(profile!) : null,
    basedOn: profile?.name ?? "Default",
    name,
    definition,
    apiConnectionIDs,
    initial: JSON.stringify({ name, definition, apiConnectionIDs }),
    resolution: profile?.ready ?? profile?.desired,
  };
}
export const assignmentsChanged = (editor: Editor) =>
  JSON.stringify(editor.apiConnectionIDs) !== JSON.stringify(editor.base?.api_connection_ids ?? []);
export const editorDirty = (editor: Editor) =>
  editor.initial !==
  JSON.stringify({ name: editor.name, definition: editor.definition, apiConnectionIDs: editor.apiConnectionIDs });
function componentVersion(
  { key, choice, kind }: ReturnType<typeof components>[number],
  latest: Record<string, string>,
  resolution?: EnvironmentResolution,
) {
  if (choice.selector.kind === "exact") return choice.selector.version;
  const resolved = latest[key] ?? (
    kind === "tools" ? resolution?.tools.find(item => item.id === choice.id)?.version
      : kind === "services" ? resolution?.services.find(item => item.id === choice.id)?.version
      : resolution?.browser?.id === choice.id ? resolution.browser.version : undefined
  );
  return resolved ? `Latest (${resolved})` : "Latest";
}
export function EnvironmentSummary({
  definition,
  name,
  latest = {},
  resolution,
  catalog = [],
  layout,
  label = "Environment components",
}: {
  definition: EnvironmentDefinition;
  name?: string;
  latest?: Record<string, string>;
  resolution?: EnvironmentResolution;
  catalog?: Component[];
  layout?: "profile-row";
  label?: string;
}) {
  const items = components(definition);
  return (
    <>
      {name && <p className="design-summary-name">{name}</p>}
      {items.length ? (
        <ul className={layout === "profile-row" ? "profile-components" : "design-summary-list"} aria-label={label}>
          {items.map(item => {
            const { key, choice, kind } = item;
            const component = metadata(choice.id, kind, catalog);
            const componentName = layout === "profile-row" ? profileComponentName(component) : component.name;
            const version = componentVersion(item, latest, resolution);
            const mode = choice.id === "mongo" && kind === "services"
              ? choice.mongo_mode === "replica_set" ? "Replica set" : "Standalone"
              : undefined;
            return layout === "profile-row"
              ? <li key={key} className="profile-component">
                  <span className="profile-component-name">{componentName}</span>
                  <span className="profile-component-version">{version}</span>
                  {mode && <span className="profile-component-detail">{mode}</span>}
                </li>
              : <li key={key}>{`${componentName} · ${version}${mode ? " · " + mode : ""}`}</li>;
          })}
        </ul>
      ) : (
        <p className="design-hint">No components added.</p>
      )}
    </>
  );
}
export function ProfileEditor({
  editor,
  onChange,
  onSave,
  onDiscardCandidate,
  saving,
  current,
  onReload,
  onPickerChange,
  onKeepProfileChange,
  onDelete,
  onDeletingChange,
  connectionList,
  dialogActions,
  discardConfirmation,
  onCreateBasedOn,
}: {
  connectionList?: APIConnectionList;
  // Opens Create with this profile's components; offered for Default.
  onCreateBasedOn?: () => void;
  dialogActions?: ReactNode;
  discardConfirmation?: ReactNode;
  editor: Editor;
  onChange: (editor: Editor) => void;
  onSave: () => void;
  // Discards the pending candidate; absent where discarding is not offered.
  onDiscardCandidate?: (base: EnvironmentProfile) => void;
  saving: boolean;
  current?: EnvironmentProfile;
  onReload: () => void;
  onPickerChange?: (close: ((restoreFocus?: boolean) => void) | null) => void;
  onKeepProfileChange?: (keep: (() => void) | null) => void;
  onDelete?: (base: EnvironmentProfile) => Promise<void>;
  onDeletingChange?: (deleting: boolean) => void;
}) {
  const nameId = useId();
  const nameInput = useRef<HTMLInputElement>(null);
  const [confirmingDelete, setConfirmingDelete] = useState(false);
  const suspended = useAccess().phase !== "ready";
  const [deleting, setDeleting] = useState(false);
  const deleteTrigger = useRef<HTMLButtonElement>(null);
  const keepProfile = useRef<HTMLButtonElement>(null);
  useEffect(() => {
    if (confirmingDelete && !suspended) keepProfile.current?.focus({ preventScroll: true });
  }, [confirmingDelete, suspended]);
  const busy = saving || deleting;
  // Pandbox maintains Default's components; only its API connections are the user's.
  const systemProfile = editor.base?.id === "default";
  // Default's view and "Create a profile based on Default" both show the live
  // recipe; a pending upgrade is reported by the candidate status below.
  const systemComponents = systemProfile ? components(editor.base!.definition) : [];
  // The draft keeps its base; candidate state follows the latest observation.
  const candidate = current && current.id === editor.base?.id ? current.candidate : editor.base?.candidate;
  const closeDelete = () => {
    if (deleting) return;
    setConfirmingDelete(false);
    requestAnimationFrame(() =>
      deleteTrigger.current?.focus({ preventScroll: true }),
    );
  };
  const deleteProfile = async () => {
    if (deleting || !editor.base || !onDelete) return;
    const base = editor.base;
    setDeleting(true);
    onDeletingChange?.(true);
    try {
      await onDelete(base);
    } catch {
      // The shared data layer reports a conflict or an unconfirmed outcome.
    } finally {
      setConfirmingDelete(false);
      setDeleting(false);
      onDeletingChange?.(false);
      requestAnimationFrame(() =>
        deleteTrigger.current?.focus({ preventScroll: true }),
      );
    }
  };
  const [picker, setPicker] = useState<Picker | null>(null);
  const [expanded, setExpanded] = useState<string | null>(null);
  const [latest, setLatest] = useState<Record<string, string>>({});
  const [catalog, setCatalog] = useState<Component[]>([]);
  const form = useRef<HTMLFormElement>(null);
  const createBasedOn = useRef<HTMLButtonElement>(null);
  useEffect(() => {
    (nameInput.current ?? createBasedOn.current)?.focus({ preventScroll: true });
  }, []);
  const [fullResolution, setFullResolution] = useState<EnvironmentResolution>();
  useEffect(() => {
    if (!editor.compact || !editor.sourceID) return;
    const controller = new AbortController();
    void api
      .environmentProfile(editor.sourceID, controller.signal)
      .then(({ profile }) => {
        if (!controller.signal.aborted)
          setFullResolution(profile.ready ?? profile.desired);
      })
      .catch(() => {});
    return () => controller.abort();
  }, [editor.sourceID, editor.compact]);
  const resolution = fullResolution ?? editor.resolution;
  const items = components(editor.definition);
  useEffect(() => {
    const controller = new AbortController();
    for (const { kind, choice } of items) {
      if (metadata(choice.id, kind).description) continue;
      void api
        .components(choice.id, 1, controller.signal)
        .then((result) => {
          if (controller.signal.aborted) return;
          const component = result.components.find(
            (item) => item.kind === kind && item.short === choice.id,
          );
          if (component)
            setCatalog((current) => [
              ...current.filter(
                (item) => item.kind !== kind || item.short !== choice.id,
              ),
              component,
            ]);
        })
        .catch(() => {
          /* A catalog outage does not erase the saved component. */
        });
    }
    return () => controller.abort();
  }, [items.map((item) => item.key).join(",")]);
  const missingLatest = items
    .filter(
      ({ key, choice, kind }) =>
        choice.selector.kind === "latest" &&
        !latest[key] &&
        !(
          kind === "tools"
            ? editor.resolution?.tools
            : kind === "services"
              ? editor.resolution?.services
              : editor.resolution?.browser
                ? [editor.resolution.browser]
                : []
        )?.some((item) => item.id === choice.id),
    )
    .map((item) => ({ kind: item.kind, id: item.choice.id, key: item.key }));
  const latestRequests = useRef(new Set<string>());
  useEffect(() => {
    const controller = new AbortController();
    for (const item of missingLatest) {
      if (latestRequests.current.has(item.key)) continue;
      latestRequests.current.add(item.key);
      void observeComponentCatalog(
        item.kind,
        item.id,
        "",
        controller.signal,
        (result) => {
          if (
            !controller.signal.aborted &&
            result.fresh &&
            result.latest_version
          )
            setLatest((current) => ({
              ...current,
              [item.key]: result.latest_version!,
            }));
        },
      ).catch(() => {
        /* The picker shows the durable failure and Retry action. */
      });
    }
    return () => {
      controller.abort();
      for (const item of missingLatest) latestRequests.current.delete(item.key);
    };
  }, [items.map((item) => item.key).join(",")]);
  const closePicker = (restoreFocus = true) => {
    const previous = picker;
    setPicker(null);
    if (!restoreFocus) return;
    requestAnimationFrame(() => {
      const button =
        previous?.type === "versions"
          ? form.current?.querySelector<HTMLElement>(
              '[data-key="' +
                previous.kind +
                ":" +
                previous.choice.id +
                '"] .design-version-trigger',
            )
          : form.current?.querySelector<HTMLElement>(".design-add");
      button?.focus({ preventScroll: true });
    });
  };
  useEffect(() => {
    onPickerChange?.(picker ? closePicker : null);
    onKeepProfileChange?.(confirmingDelete ? closeDelete : null);
    return () => {
      onPickerChange?.(null);
      onKeepProfileChange?.(null);
    };
  });
  const chooseComponent = (component: Component) => {
    setCatalog((current) => [
      ...current.filter(
        (item) =>
          item.short !== component.short || item.kind !== component.kind,
      ),
      component,
    ]);
    onChange({
      ...editor,
      definition: changeComponent(
        editor.definition,
        component.kind,
        {
          id: component.short,
          selector: { kind: "latest" },
          ...(component.kind === "services" && component.short === "mongo"
            ? { mongo_mode: "standalone" as const }
            : {}),
        },
        component.short,
      ),
    });
    closePicker();
  };
  const invalid = items.some(
    ({ choice }) =>
      choice.selector.kind === "exact" && !choice.selector.version,
  );
  // Without a loaded list the assignment write is skipped, so only a changed
  // selection has to wait; definition-only edits can still be saved.
  const assignmentsUnavailable = Boolean(connectionList && connectionList.phase !== "ready" && assignmentsChanged(editor));
  const diagnosticDisabled = !editor.name.trim() || invalid || busy || assignmentsUnavailable;
  const diagnosticReason = busy
    ? "submitting"
    : !editor.name.trim()
      ? "profile_name_missing"
      : invalid
        ? "component_version_missing"
        : assignmentsUnavailable ? "api_connections_unavailable" : "none";
  useEffect(() => {
    diagnoseConnection("action_blocked", {
      endpoint_category: "profile_save",
      profile_id: editor.base?.id,
      outcome: diagnosticDisabled ? "disabled" : "enabled",
      blocked_reason: diagnosticReason,
    });
  }, [diagnosticDisabled, diagnosticReason, editor.base?.id]);
  const pickerView = picker && (
    <ComponentPicker
      key={
        picker.type === "versions"
          ? picker.kind + ":" + picker.choice.id
          : "components"
      }
      picker={picker}
      definition={editor.definition}
      onClose={closePicker}
      onComponent={chooseComponent}
      onVersion={(selector) => {
        if (picker.type === "versions") {
          const current = components(editor.definition).find(
            (item) =>
              item.kind === picker.kind && item.choice.id === picker.choice.id,
          );
          if (current)
            onChange({
              ...editor,
              definition: changeComponent(
                editor.definition,
                picker.kind,
                { ...current.choice, selector },
                current.choice.id,
              ),
            });
        }
        closePicker();
      }}
      onLatest={(key, version) =>
        setLatest((current) =>
          current[key] === version ? current : { ...current, [key]: version },
        )
      }
    />
  );
  const connections = connectionList && (
    <ProfileAPIConnections name={editor.name || "New profile"} selected={editor.apiConnectionIDs}
      onChange={apiConnectionIDs => onChange({...editor, apiConnectionIDs})}
      list={connectionList} disabled={busy || suspended} />
  );
  return (
    <form
      ref={form}
      className="design-editor-form profile-editor design-form"
      onKeyDown={confirmingDelete ? event => {
        if (event.key !== "Escape") return;
        event.preventDefault();
        event.stopPropagation();
        closeDelete();
      } : undefined}
      onSubmit={(event) => {
        event.preventDefault();
        diagnoseConnection("action_request", {
          endpoint_category: "profile_save",
          profile_id: editor.base?.id,
          outcome: diagnosticDisabled ? "blocked" : "clicked",
          blocked_reason: diagnosticReason,
        });
        if (!diagnosticDisabled && !discardConfirmation && !confirmingDelete) onSave();
      }}
    >
      {!systemProfile && <div className="design-name">
        <Field label="Profile name" htmlFor={nameId} />
        <Input
          ref={nameInput}
          id={nameId}
          aria-label="Profile name"
          placeholder="e.g. Backend development"
          required
          maxLength={80}
          autoComplete="off"
          value={editor.name}
          disabled={busy}
          onChange={(event) =>
            onChange({ ...editor, name: event.target.value })
          }
        />
        {!editor.base && <p className="design-hint" data-based-on>
          Based on {editor.basedOn}. Add or remove components to make it yours.
        </p>}
      </div>}
      <section className="design-section" data-component-section="components">
        <div className="design-section-heading">
          <h2>Components</h2>
          <span className="design-count">{(systemProfile ? systemComponents : items).length || ""}</span>
        </div>
        {systemProfile ? <>
          <EnvironmentSummary definition={editor.base!.definition} latest={latest} resolution={resolution} catalog={catalog}
            layout="profile-row" label="Default components" />
          <p className="design-hint" data-system-profile>
            Pandbox maintains Default's components and keeps them up to date. To change them, create a profile based on Default.
          </p>
          {onCreateBasedOn && <Button ref={createBasedOn} appearance="editor" variant="secondary" className="design-create-based-on"
            disabled={busy} onClick={onCreateBasedOn}>
            Create a profile based on Default
          </Button>}
        </> : <>
          <div className="design-component-list" data-list="components">
            {items.map(item => {
              const { choice, kind, key } = item;
              const version = componentVersion(item, latest, resolution);
              const tool = metadata(choice.id, kind, catalog);
              const componentName = profileComponentName(tool);
              const isExpanded = expanded === key;
              const settingsId = `${nameId}-${key}-settings`;
              const hasVersionPicker = picker?.type === "versions" && picker.choice.id === choice.id && picker.kind === kind;
              return (
                <div
                  key={key}
                  data-key={key}
                  data-id={choice.id}
                  data-kind={kind}
                  className="design-component-row"
                >
                  <div className="design-component-main">
                    <DisclosureTrigger
                      className="design-component-name"
                      appearance="plain"
                      aria-label={"Settings for " + componentName}
                      expanded={isExpanded}
                      controls={settingsId}
                      disabled={busy}
                      onClick={() => setExpanded(isExpanded ? null : key)}
                    >
                      <span
                        className="design-component-symbol"
                        aria-hidden="true"
                      >
                        {tool.symbol}
                      </span>
                      <span>
                        <strong>{componentName}</strong>
                        <small>
                          {choice.id === "mongo" && kind === "services"
                            ? choice.mongo_mode === "replica_set"
                              ? "Replica set"
                              : "Standalone"
                            : tool.purpose}
                        </small>
                      </span>
                    </DisclosureTrigger>
                    <Button
                      appearance="editor"
                      variant="secondary"
                      className="design-version-trigger"
                      aria-label={"Version for " + componentName + ": " + version}
                      aria-expanded={hasVersionPicker}
                      disabled={busy}
                      onClick={() => {
                        if (hasVersionPicker) closePicker();
                        else setPicker({ type: "versions", kind, choice, name: componentName });
                      }}
                    >
                      {version + " ▾"}
                    </Button>
                    <Button
                      appearance="icon"
                      variant="danger"
                      aria-label={"Remove " + componentName}
                      disabled={busy}
                      onClick={() => {
                        onChange({
                          ...editor,
                          definition: changeComponent(
                            editor.definition,
                            kind,
                            null,
                            choice.id,
                          ),
                        });
                        if (hasVersionPicker) setPicker(null);
                      }}
                    >
                      ×
                    </Button>
                  </div>
                  <div className="design-component-settings" id={settingsId} hidden={!isExpanded}>
                    {choice.id === "mongo" && kind === "services" ? (
                      <Field unstyled label="Mode">
                        <select
                          aria-label="Mongo mode"
                          disabled={busy}
                          value={choice.mongo_mode}
                          onChange={(event) =>
                            onChange({
                              ...editor,
                              definition: changeComponent(
                                editor.definition,
                                kind,
                                {
                                  ...choice,
                                  mongo_mode: event.target.value as
                                    | "standalone"
                                    | "replica_set",
                                },
                                choice.id,
                              ),
                            })
                          }
                        >
                          <option value="standalone">Standalone</option>
                          <option value="replica_set">Replica set</option>
                        </select>
                      </Field>
                    ) : (
                      <p>{tool.description}</p>
                    )}
                  </div>
                  <div className="design-version-host">
                    {hasVersionPicker ? pickerView : null}
                  </div>
                </div>
              );
            })}
          </div>
          <Button
            appearance="editor"
            variant="dashed"
            className="design-add"
            aria-expanded={picker?.type === "components"}
            hidden={picker?.type === "components"}
            disabled={busy}
            onClick={() => setPicker({ type: "components" })}
          >
            + Add component
          </Button>
          <div className="design-picker-host" data-picker="components">
            {picker?.type === "components" ? pickerView : null}
          </div>
        </>}
      </section>
      {editor.base &&
        current &&
        current.id === editor.base.id &&
        (current.revision !== editor.base.revision || (current.api_connections_revision ?? 0) !== (editor.base.api_connections_revision ?? 0)) && (
          <Button
            variant="link"
            disabled={busy}
            onClick={onReload}
          >
            Reload current profile
          </Button>
        )}
      {candidate && (
        <div className="design-hint" role="status" data-profile-candidate>
          <p>
            {candidate.state === "failed"
              ? "Change was not applied: " + (candidate.reason || "verification failed.")
              : "Change is being verified; sandboxes keep using the current environment."}
          </p>
          {!systemProfile && onDiscardCandidate && (
            <Button
              variant="link"
              disabled={busy}
              onClick={() => onDiscardCandidate(editor.base!)}
            >
              Discard change
            </Button>
          )}
        </div>
      )}
      {current?.id === editor.base?.id && current?.preparation && (
        <PreparationStatus profile={current} />
      )}
      {connections}
      {confirmingDelete ? <div className="design-discard">
        <p role="alert">Delete “{editor.base?.name}”? Existing sandboxes and their data will be kept.</p>
        <DialogActions align="start">
          <Button ref={keepProfile} appearance="editor" variant="link" disabled={busy} onClick={closeDelete}>Keep profile</Button>
          <Button appearance="editor" variant="danger-link" disabled={busy} onClick={() => void deleteProfile()}>
            {deleting ? "Deleting…" : "Delete profile"}
          </Button>
        </DialogActions>
      </div> : discardConfirmation || <DialogActions className="design-footer">
        <p className="design-hint" data-save-hint>
          {invalid
            ? "Choose an available version for each component."
            : !editor.name.trim()
              ? "Give your profile a name to save it."
              : systemProfile ? "Save to update Default's API connections."
              : editor.base ? "Save your changes. Updated components start a new build."
                : "Save this reusable profile and prepare its environment."}
        </p>
        {dialogActions}
        <Button
          type="submit"
          appearance="editor"
          disabled={!editor.name.trim() || invalid || busy || assignmentsUnavailable}
        >
          {saving && !deleting ? "Saving…" : editor.base ? "Save changes" : "Save and prepare"}
        </Button>
      </DialogActions>}

      {editor.base && !systemProfile && onDelete && (
        <div className="design-profile-delete" data-profile-delete>
          <Button
            ref={deleteTrigger}
            appearance="editor"
            variant="danger"
            disabled={busy || confirmingDelete || !!discardConfirmation}
            onClick={() => {
              setPicker(null);
              setConfirmingDelete(true);
            }}
          >
            Delete this profile
          </Button>
        </div>
      )}
    </form>
  );
}
