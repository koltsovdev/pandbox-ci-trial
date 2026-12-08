import { useEffect, useId, useRef, useState, type FormEvent } from "react";
import { APIError, api, type GitIdentity, type GitIdentitySettings as Settings } from "../../api";
import { Button } from "../../ui/Button";
import { Field } from "../../ui/Field";
import { Input } from "../../ui/Input";
import { SettingsGroup } from "../../ui/SettingsGroup";
import { isAuthInterruption, resourceError } from "../auth/authOutcome";
import "./git-identity.css";

const author = (identity: GitIdentity) => `${identity.name} <${identity.email}>`;

function checkedSettings(value: Settings) {
  if (!Number.isSafeInteger(value?.revision) || typeof value.name !== "string" || typeof value.email !== "string" ||
    typeof value.default?.name !== "string" || typeof value.default?.email !== "string") {
    throw new Error("Invalid Git identity response");
  }
  return value;
}

// The author and committer new sandboxes write into their global Git
// configuration. One identity serves every Git source.
export function GitIdentitySettings() {
  const id = useId();
  const [saved, setSaved] = useState<Settings>();
  const [name, setName] = useState("");
  const [email, setEmail] = useState("");
  const [busy, setBusy] = useState(false);
  const [confirmed, setConfirmed] = useState(false);
  const [error, setError] = useState("");
  const pending = useRef(false);

  const show = (value: Settings) => {
    setSaved(value);
    setName(value.name);
    setEmail(value.email);
  };

  useEffect(() => {
    const read = new AbortController();
    api.gitIdentitySettings(read.signal).then(value => {
      if (!read.signal.aborted) show(checkedSettings(value));
    }).catch(reason => {
      if (!read.signal.aborted && !isAuthInterruption(reason)) setError(resourceError(reason, "Git identity settings are unavailable."));
    });
    return () => read.abort();
  }, []);

  const changed = !!saved && (name.trim() !== saved.name || email.trim() !== saved.email);

  const submit = async (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault();
    if (!saved || !changed || pending.current) return;
    pending.current = true;
    setBusy(true);
    setConfirmed(false);
    setError("");
    try {
      show(checkedSettings(await api.saveGitIdentitySettings(saved.revision, name, email)));
      setConfirmed(true);
    } catch (reason) {
      if (reason instanceof APIError && reason.code === "revision_conflict") {
        // Show the saved identity; if it cannot be read, keep the draft.
        await api.gitIdentitySettings().then(current => show(checkedSettings(current))).catch(() => undefined);
      }
      if (!isAuthInterruption(reason)) setError(resourceError(reason, "Could not save the Git identity."));
    } finally {
      pending.current = false;
      setBusy(false);
    }
  };

  const current = saved && (saved.name || saved.email ? author(saved) : `${author(saved.default)}, the default`);
  return <section aria-labelledby={id + "-title"}>
    <h3 id={id + "-title"}>Git identity</h3>
    <SettingsGroup className="git-identity">
      <form aria-labelledby={id + "-title"} onSubmit={submit}>
        <p className="git-identity-state">{current ? `New sandboxes commit as ${current}.` : error ? "The saved Git identity is unavailable." : "Loading…"}</p>
        <div className="git-identity-fields">
          <Field label="Name" htmlFor={id + "-name"}>
            <Input id={id + "-name"} value={name} placeholder={saved?.default.name} autoComplete="off" spellCheck={false}
              aria-describedby={id + "-hint"} disabled={!saved || busy}
              onChange={event => { setName(event.currentTarget.value); setConfirmed(false); }} />
          </Field>
          <Field label="Email" htmlFor={id + "-email"}>
            <Input id={id + "-email"} inputMode="email" value={email} placeholder={saved?.default.email} autoComplete="off" spellCheck={false}
              aria-describedby={id + "-hint"} disabled={!saved || busy}
              onChange={event => { setEmail(event.currentTarget.value); setConfirmed(false); }} />
          </Field>
        </div>
        <p id={id + "-hint"} className="git-identity-hint">
          Applies to new sandboxes. A repository's own <code>git config user.name</code> and <code>user.email</code> override it. Clear both fields to use the default.
        </p>
        <div className="git-identity-actions">
          <Button type="submit" appearance="compact" disabled={!changed || busy}>{busy ? "Saving…" : "Save"}</Button>
          <span role="status" className="git-identity-hint">{confirmed ? "Saved" : ""}</span>
        </div>
        {error && <p role="alert" className="git-identity-error">{error}</p>}
      </form>
    </SettingsGroup>
  </section>;
}
