import { useProtectedRead } from "./features/auth/useProtectedRead";
import { isAuthInterruption, resourceError } from "./features/auth/authOutcome";
import { useRef, useState } from "react";
import { api, type ConversationHistorySettings } from "./api";

import { RetentionLimitForm } from "./RetentionLimitForm";
import { DateTime, formatDateTime, useDateTime } from "./ui/DateTime";

const GiB = 1024 ** 3;
const day = 24 * 60 * 60 * 1000;

const collectionNames: Record<string, string> = {
  conversation_events: "Events",
  conversation_messages: "Messages",
  conversations: "Conversation states",
  conversation_retention: "Retention records",
};
const categoryNames: Record<string, string> = {
  messages: "Messages and agent texts",
  tools: "Tools and their output",
  other_content: "Other conversation content",
  service: "Service data",
};

function gib(bytes: number) {
  return `${(bytes / GiB).toFixed(3)} GiB`;
}

/** The limit in the field, in GiB: the shortest decimal that is saved as the same bytes (ten decimals are a tenth of a byte). */
export function gibValue(bytes: number) {
  for (let digits = 0; digits < 10; digits++) {
    const value = Number((bytes / GiB).toFixed(digits));
    if (Math.round(value * GiB) === bytes) return String(value);
  }
  return String(Number((bytes / GiB).toFixed(10)));
}

/** "the oldest record: <date>, N days ago" of one collection. */
export function oldestRecord(at: string, timeZone: string | null, now = Date.now()) {
  const date = formatDateTime(at, timeZone, { style: "date" });
  const ms = Date.parse(at);
  if (!Number.isFinite(ms)) return `the oldest record: ${date}`;
  const days = Math.max(0, Math.floor((now - ms) / day));
  return `the oldest record: ${date}, ${days} ${days === 1 ? "day" : "days"} ago`;
}

export function ConversationHistoryStorage({ readOnly = false }: { readOnly?: boolean }) {
  const { timeZone } = useDateTime();
  const [settings, setSettings] = useState<ConversationHistorySettings | null>(null);
  const [value, setValue] = useState("");
  const [readError, setReadError] = useState("");
  const [saveError, setSaveError] = useState("");
  const [saving, setSaving] = useState(false);
  const [saved, setSaved] = useState(false);
  const generation = useRef(0);
  const dirty = useRef(false);
  const revision = useRef(0);
  useProtectedRead(() => {
    let active = true;
    const load = async () => {
      const observed = generation.current;
      try {
        const result = await api.conversationHistory();
        if (!active || observed !== generation.current || result.policy.revision < revision.current) return;
        revision.current = result.policy.revision;
        setSettings(result);
        setReadError("");
        if (!dirty.current) setValue(gibValue(result.policy.conversation_history_limit_bytes));
      } catch (reason) {
        if (isAuthInterruption(reason)) return;
        if (active && observed === generation.current) setReadError("Conversation history settings are unavailable.");
      }
    };
    void load();
    const focus = () => {
      void load();
    };
    window.addEventListener("focus", focus);
    return () => {
      active = false;
      window.removeEventListener("focus", focus);
    };
  }, []);
  const policy = settings?.policy;
  const usage = settings?.usage;
  const enforcementWarning = usage?.error &&
    `The last history pass failed (${usage.error}); it is retried. Until it succeeds the limit may not be kept.`;
  // A fraction of a GiB is saved as whole bytes.
  const bytes = Math.round(Number(value) * GiB);
  const valid =
    policy !== undefined &&
    value.trim() !== "" &&
    Number.isSafeInteger(bytes) &&
    bytes >= policy.min_bytes &&
    bytes <= policy.max_bytes;
  const lowering = policy !== undefined && valid && bytes < policy.conversation_history_limit_bytes;
  const canSave = policy && valid && !saving &&
    (bytes !== policy.conversation_history_limit_bytes || Boolean(readError || saveError || enforcementWarning));
  const save = async () => {
    if (!policy || !canSave) return;
    generation.current++;
    setSaving(true);
    setSaved(false);
    setSaveError("");
    try {
      const result = await api.saveConversationHistory(policy.revision, bytes);
      generation.current++;
      revision.current = result.policy.revision;
      setSettings(result);
      setReadError("");
      setValue(gibValue(result.policy.conversation_history_limit_bytes));
      dirty.current = false;
      setSaved(true);
    } catch (failure) {
      setSaveError(resourceError(failure, "Could not save conversation history settings."));
    } finally {
      setSaving(false);
    }
  };
  if (readOnly) return (
    <section className="settings-section" aria-label="Conversation history storage">
      <h3>Conversation history storage</h3>
      {usage && (
        <p>
          Used:{" "}
          {usage.state === "complete" && usage.used_bytes !== undefined
            ? `${gib(usage.used_bytes)} of ${gib(policy!.conversation_history_limit_bytes)}${usage.over_limit ? " (over the limit)" : ""}`
            : usage.state === "failed"
              ? "Unavailable"
              : "Estimating…"}
          {usage.observed_at && <> · estimated <DateTime value={usage.observed_at} /></>}
        </p>
      )}
      {usage && usage.state === "complete" && (
        <>
          <ul aria-label="Conversation history breakdown">
            {usage.categories.map((category) => (
              <li key={category.name}>
                {categoryNames[category.name] ?? category.name}: {gib(category.used_bytes)}
              </li>
            ))}
          </ul>
          <ul aria-label="Conversation history collections">
            {usage.collections.map((collection) => (
              <li key={collection.name}>
                {collectionNames[collection.name] ?? collection.name}: {gib(collection.used_bytes)}
                {collection.oldest_record_at && `, ${oldestRecord(collection.oldest_record_at, timeZone)}`}
              </li>
            ))}
          </ul>
        </>
      )}
      {enforcementWarning && <p role="status">{enforcementWarning}</p>}
      {readError && <p role="alert">{readError}</p>}
    </section>
  );

  return (
    <RetentionLimitForm
      id="conversation-history"
      label="Conversation history limit"
      formName="Conversation history storage"
      limitBytes={policy?.conversation_history_limit_bytes}
      usedBytes={!readError && usage?.state === "complete" ? usage.used_bytes : undefined}
      usageObservedAt={!readError && usage?.state === "complete" && usage.used_bytes !== undefined ? usage.observed_at : undefined}
      input={{
        min: policy ? policy.min_bytes / GiB : undefined,
        value,
        disabled: !policy || saving,
        "aria-invalid": Boolean(policy && !valid),
        onChange: event => {
          dirty.current = true;
          setSaved(false);
          setValue(event.currentTarget.value);
        },
      }}
      canSave={Boolean(canSave)}
      saving={saving}
      warning={lowering ? "Lowering this limit removes the oldest conversation history." : undefined}
      onSubmit={event => { event.preventDefault(); void save(); }}
    >
      {enforcementWarning && <p className="account-retention-warning" role="status">{enforcementWarning}</p>}
      <p className="account-feedback" role="status" data-saved={saved || undefined}>{saved ? "Saved" : ""}</p>
      {readError && <p className="account-pair-error" role="alert">{readError}</p>}
      {saveError && <p className="account-pair-error" role="alert">{saveError}</p>}
    </RetentionLimitForm>
  );
}
