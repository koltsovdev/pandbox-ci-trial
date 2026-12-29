import { Button } from "../../ui/Button";
import { Checkbox } from "../../ui/Checkbox";
import { DateTime } from "../../ui/DateTime";
import { DialogActions } from "../../ui/DialogActions";
import { Disclosure } from "../../ui/Disclosure";
import { Field } from "../../ui/Field";
import { Input } from "../../ui/Input";
import { useCopyText } from "../../ui/useCopyText";
import { useRef, useState, type FormEvent } from "react";
import { api, APIError, type ServiceToken } from "../../api";
import { ErrorText } from "../../StatusText";
import { useAuthControls } from "../auth/AuthControls";
import { isMFARejection, reportResourceError, resourceError } from "../auth/authOutcome";
import { useAccess, useProtectedRead } from "../auth/useProtectedRead";
import { IntegrationDialog } from "./IntegrationDialog";
import "./pandbox-api.css";

const scopeGroups = [
  { access: "read", label: "Read", resources: ["Sessions", "Executions", "Terminals", "Repositories", "Resources"] },
  { access: "write", label: "Write", resources: ["Sessions", "Executions", "Terminals"] },
];
const scopeLabels = new Map<string, string>(scopeGroups.flatMap(({ access, label, resources }) =>
  resources.map(resource => {
    const name = resource.toLowerCase();
    return [`${name}:${access}`, `${label} ${name}`] as const;
  }),
));
const serviceTokenScopes = [...scopeLabels.keys()];

function TokenSecret({ secret, onSaved }: { secret: string; onSaved: () => void }) {
  const { copyTarget, copyStatus, copy } = useCopyText<HTMLTextAreaElement>(secret);
  return (
    <IntegrationDialog opened title="Token created" className="token-dialog" size="33rem">
      <div className="token-dialog-content">
        <p className="token-dialog-copy">Copy and store this token now. It’s shown only once.</p>
        <div className="token-secret-box">
          <textarea className="form-field-control" aria-label="Token secret" rows={2} spellCheck={false} readOnly ref={copyTarget} value={secret} />
          <Button type="button" variant="secondary" className="token-copy-button secondary" data-autofocus onClick={() => void copy()}>{copyStatus === "copied" ? "Copied" : "Copy token"}</Button>
        </div>
        <p className={`token-copy-status${copyStatus === "copied" ? " token-copy-announcement" : ""}`} role="status">
          {copyStatus === "copied" ? "Token copied" : copyStatus === "manual" && "Press Ctrl+C or ⌘C to copy the selected token."}
        </p>
        <DialogActions className="token-dialog-actions"><Button type="button" className="design-primary" onClick={onSaved}>I saved the token</Button></DialogActions>
      </div>
    </IntegrationDialog>
  );
}

export function APIAccessPanel() {
  const { requestFresh, resumeAfterMFA } = useAuthControls();
  const ready = useAccess().phase === "ready";
  const [editor, setEditor] = useState(false);
  const [verifying, setVerifying] = useState(false);
  const [revokeTarget, setRevokeTarget] = useState<ServiceToken | null>(null);
  const [tokens, setTokens] = useState<ServiceToken[]>([]);
  const [name, setName] = useState("");
  const [scopes, setScopes] = useState<string[]>(["sessions:read"]);
  const [secret, setSecret] = useState("");
  const [error, setError] = useState("");
  const [listError, setListError] = useState("");
  const [submitting, setSubmitting] = useState(false);
  const creating = useRef(false);
  const tokenRevision = useRef(0);
  const tokenReadSequence = useRef(0);
  const acceptedTokens = useRef(
    new Map<string, ServiceToken>(),
  );
  const revokedTokens = useRef(new Set<string>());
  const revoking = useRef(new Set<string>());
  const [revokeBusy, setRevokeBusy] = useState<string[]>([]);
  const [revokeErrors, setRevokeErrors] = useState<Record<string, string>>({});
  const cancelCreate = () => setEditor(false);
  const cancelRevoke = () => setRevokeTarget(null);
  const refreshTokens = async () => {
    const revision = tokenRevision.current;
    const sequence = ++tokenReadSequence.current;
    try {
      const result = await api.serviceTokens();
      if (
        revision !== tokenRevision.current ||
        sequence !== tokenReadSequence.current
      )
        return;
      const records = new Map(
        (result.service_tokens ?? [])
          .filter(
            (record) =>
              !record.revoked_at && !revokedTokens.current.has(record.id),
          )
          .map((record) => [record.id, record]),
      );
      for (const [id, record] of acceptedTokens.current) {
        if (records.has(id)) acceptedTokens.current.delete(id);
        else records.set(id, record);
      }
      setTokens([...records.values()].sort((left, right) => Date.parse(right.created_at) - Date.parse(left.created_at)));
      setListError("");
    } catch (reason) {
      if (
        revision === tokenRevision.current &&
        sequence === tokenReadSequence.current
      )
        reportResourceError(setListError, reason);
    }
  };
  useProtectedRead(() => {
    void refreshTokens();
  }, []);
  const finishCreate = () => {
    creating.current = false;
    setVerifying(false);
    setSubmitting(false);
  };
  const issue = async (tokenName: string, tokenScopes: string[]) => {
    const result = await api.createServiceToken(tokenName, tokenScopes);
    tokenRevision.current++;
    acceptedTokens.current.set(result.service_token.id, result.service_token);
    setTokens((current) => [
      result.service_token,
      ...current.filter((value) => value.id !== result.service_token.id),
    ]);
    setEditor(false);
    setSecret(result.token);
    setName("");
    // The POST outcome is final. A separate list failure cannot reissue or erase it.
    void refreshTokens();
  };
  const create = async (event: FormEvent) => {
    event.preventDefault();
    if (creating.current || secret || !name.trim() || !scopes.length) return;
    setError("");
    creating.current = true;
    setSubmitting(true);
    const tokenName = name;
    const tokenScopes = [...scopes];
    const retry = async () => {
      try {
        await issue(tokenName, tokenScopes);
      } catch (reason) {
        setError(resourceError(reason));
      } finally {
        finishCreate();
      }
    };
    let waiting = false;
    try {
      await issue(tokenName, tokenScopes);
    } catch (reason) {
      if (
        reason instanceof APIError &&
        reason.code === "recent_auth_required"
      ) {
        waiting = true;
        setVerifying(true);
        requestFresh(retry, finishCreate, "token");
      } else if (isMFARejection(reason)) {
        waiting = true;
        setVerifying(true);
        resumeAfterMFA(retry, finishCreate);
      } else setError(resourceError(reason));
    } finally {
      if (!waiting) finishCreate();
    }
  };
  const revoke = async (id: string) => {
    if (revoking.current.has(id)) return;
    revoking.current.add(id);
    setRevokeBusy([...revoking.current]);
    setRevokeErrors((current) => ({ ...current, [id]: "" }));
    const finish = () => {
      setRevokeTarget(null);
      revoking.current.delete(id);
      setRevokeBusy([...revoking.current]);
    };
    const submit = async () => {
      await api.revokeServiceToken(id);
      tokenRevision.current++;
      acceptedTokens.current.delete(id);
      revokedTokens.current.add(id);
      setTokens((current) => current.filter((value) => value.id !== id));
      void refreshTokens();
    };
    const retry = async () => {
      try {
        await submit();
      } catch (reason) {
        setRevokeErrors((current) => ({ ...current, [id]: resourceError(reason) }));
      } finally {
        finish();
      }
    };
    let waiting = false;
    try {
      await submit();
    } catch (reason) {
      if (isMFARejection(reason)) {
        waiting = true;
        resumeAfterMFA(retry, finish);
      } else
        setRevokeErrors((current) => ({ ...current, [id]: resourceError(reason) }));
    } finally {
      if (!waiting) finish();
    }
  };
  const revokingTarget = Boolean(revokeTarget && revokeBusy.includes(revokeTarget.id));
  return (
    <section className="pandbox-api-design" aria-label="Pandbox API">
      <header className="token-heading">
        <h2>Pandbox API</h2>
        <Button type="button" variant="secondary" className="token-create" onClick={() => {
          setName("");
          setScopes(["sessions:read"]);
          setError("");
          setEditor(true);
        }}>Create token</Button>
      </header>
      {listError && <ErrorText text={`Could not refresh tokens: ${listError}`} />}
      {tokens.length ? (
        <div className="token-list">
          <div className="token-columns" aria-hidden="true"><span>Token</span><span>Last used</span></div>
          <ul className="token-rows" aria-label="API tokens">
            {tokens.map(token => (
              <li className="token-row" key={token.id}>
                <Disclosure summary={
                  <summary className="token-summary">
                    <span className="token-name">{token.name}</span>
                    <span className="token-last-used">{token.last_used_at ? <DateTime value={token.last_used_at} /> : "Never used"}</span>
                  </summary>
                }>
                  <div className="token-details">
                    <div className="token-permissions">
                      <p>Permissions</p>
                      <ul>{token.scopes.map(scope => <li key={scope}>{scopeLabels.get(scope) ?? scope}</li>)}</ul>
                    </div>
                    <Button type="button" variant="link" className="design-danger token-revoke" disabled={revokeBusy.includes(token.id)} onClick={() => {
                      setRevokeErrors(current => ({ ...current, [token.id]: "" }));
                      setRevokeTarget(token);
                    }}>{revokeBusy.includes(token.id) ? "Revoking…" : "Revoke"}</Button>
                    {revokeErrors[token.id] && (
                      <p className="token-revoke-error error" role="alert">{revokeErrors[token.id]}</p>
                    )}
                  </div>
                </Disclosure>
              </li>
            ))}
          </ul>
        </div>
      ) : !listError && <p className="token-empty">No API tokens yet.</p>}
      <IntegrationDialog opened={ready && editor && !verifying} onCancel={cancelCreate} busy={submitting} title="Create token" className="token-dialog" size="33rem">
        <form className="token-dialog-content token-editor" onSubmit={create} aria-busy={submitting}>
          <Field label="Token name">
            <Input required maxLength={80} autoComplete="off" data-autofocus disabled={submitting} value={name} onChange={event => setName(event.target.value)} />
          </Field>
          <div>
            <div className="token-permissions-heading">
              <p className="form-field-label">Permissions</p>
              <Button type="button" variant="link" className="design-link token-select-all" disabled={submitting} onClick={() =>
                setScopes(scopes.length === serviceTokenScopes.length ? [] : serviceTokenScopes)
              }>{scopes.length === serviceTokenScopes.length ? "Clear all" : "Select all"}</Button>
            </div>
            <div className="token-scope-groups">
              {scopeGroups.map(({ access, label, resources }) => (
                <fieldset key={access} disabled={submitting}>
                  <legend>{label}</legend>
                  {resources.map(resource => {
                    const scope = `${resource.toLowerCase()}:${access}`;
                    return (
                      <Checkbox key={scope} label={resource} checked={scopes.includes(scope)} value={scope} onChange={event =>
                        setScopes(current => event.target.checked
                          ? [...current, scope]
                          : current.filter(value => value !== scope))
                      } />
                    );
                  })}
                </fieldset>
              ))}
            </div>
          </div>
          {error && <ErrorText text={error} />}
          <DialogActions className="token-dialog-actions">
            <Button type="button" variant="link" className="design-link token-cancel" disabled={submitting} onClick={cancelCreate}>Cancel</Button>
            <Button type="submit" className="design-primary" disabled={submitting || !name.trim() || !scopes.length}>{submitting ? "Creating…" : "Create token"}</Button>
          </DialogActions>
        </form>
      </IntegrationDialog>
      {ready && secret && <TokenSecret secret={secret} onSaved={() => setSecret("")} />}
      <IntegrationDialog opened={ready && Boolean(revokeTarget)} onCancel={cancelRevoke} busy={revokingTarget} title="Revoke token" className="token-dialog" size="33rem">
        {revokeTarget && (
          <div className="token-dialog-content">
            <p className="token-dialog-copy">Revoke “{revokeTarget.name}”? Requests using this token will lose access immediately.</p>
            <DialogActions className="token-dialog-actions">
              <Button type="button" variant="link" className="design-link token-cancel" data-autofocus disabled={revokingTarget} onClick={cancelRevoke}>Cancel</Button>
              <Button type="button" variant="danger" className="danger" disabled={revokingTarget} onClick={() => void revoke(revokeTarget.id)}>{revokingTarget ? "Revoking…" : "Revoke token"}</Button>
            </DialogActions>
          </div>
        )}
      </IntegrationDialog>
    </section>
  );
}
