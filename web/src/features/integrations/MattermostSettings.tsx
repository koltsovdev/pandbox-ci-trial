import { useId, useLayoutEffect, useRef } from "react";
import type { MattermostChannelHeaderMode } from "../../api";
import { Button } from "../../ui/Button";
import { Field } from "../../ui/Field";
import { Input } from "../../ui/Input";
import { RadioChoices } from "../../ui/RadioChoices";
import { Select, type SelectOption } from "../../ui/Select";
import { SettingsRow } from "../../ui/SettingsRow";
import { AgentOutputSection } from "./AgentOutputSection";
import { ChatMessageFilter } from "./ChatMessageFilter";
import { BindingCodeAnnouncement, OwnerBindingCode, OwnerBindingInstructions } from "./OwnerBindingCode";
import { ServiceConnection, type ConnectionStatus } from "./ServiceConnection";
import { useMattermostSettings } from "./useMattermostSettings";

type Form = ReturnType<typeof useMattermostSettings>;

const identityStatus = {
  supported: "Using the agent name and avatar.",
  not_supported: "Using an author line because this server does not support agent names and avatars.",
  not_checked_yet: "Using an author line while support is checked.",
};

const headerModeOptions: (SelectOption & { value: MattermostChannelHeaderMode })[] = [
  { value: "off", title: "Leave header unchanged", description: "Pandbox does not change the channel header." },
  {
    value: "without_context",
    title: "Harness and model versions",
    description: "v0.171.0 · GPT-6.2 Sol · High · himalia",
  },
  {
    value: "full",
    title: "Harness and model versions, context usage",
    description: <>
      Claude Code v2.3.1 · Opus 5.5 · High · 42% · 84k / 200k · himalia<br />
      Primary v0.171.0 … | Peer Claude Code … · himalia
    </>,
  },
];

function connectionStatus({ settings, operation, error }: Form): ConnectionStatus {
  if (operation) {
    const labels = { save: "Verifying…", code: "Generating code…", disconnect: "Disconnecting…", presentation: "Saving…", "message-filter": "Saving…" };
    return { label: labels[operation], tone: "pending" };
  }
  if (settings?.bot_id) return { label: "Connected", tone: "connected" };
  if (error) return { label: "Could not connect", tone: "alert" };
  if (!settings) return { label: "Checking…", tone: "pending" };
  return { label: "Not connected", tone: "neutral" };
}

export function MattermostSettings() {
  // Keep the draft and binding poll mounted when an identity check hides the dialog.
  const form = useMattermostSettings();
  const { settings, operation } = form;
  const verified = Boolean(settings?.bot_id);
  const dialogStatus = connectionStatus(form);
  const ownerUnlinked = verified && !settings?.bound_user_id && !operation;
  return (
    <ServiceConnection
      provider="mattermost"
      status={ownerUnlinked ? "Owner not linked" : dialogStatus.label}
      tone={ownerUnlinked ? "neutral" : dialogStatus.tone}
      dialogStatus={dialogStatus}
      action={form.canDisconnect ? "Manage" : "Connect"}
      canEditIcon={verified}
      onAction={form.retry}
      busy={operation !== null}
      savedCredential={form.canDisconnect ? {
        detail: settings?.bot_username ? <>Verified bot <strong>@{settings.bot_username}</strong></> : undefined,
        lastContact: settings?.token_last_used_at ? { label: "Last used", value: settings.token_last_used_at } : undefined,
        disabled: operation !== null,
      } : undefined}
      disconnect={{ pending: operation === "disconnect", error: form.disconnectError,
        clearError: form.clearDisconnectError, run: form.disconnect }}
    >
      <MattermostSettingsForm form={form} />
    </ServiceConnection>
  );
}

function MattermostSettingsForm({ form }: { form: Form }) {
  const { settings, draft, tokenRequired, channelHeaderMode, code, codeInvalid, operation, notice, error, edit, save, issueCode, retry } = form;
  const { serverURL, publicURL, token } = draft;
  const busy = operation !== null;
  const channelHeaderID = useId();
  const verify = useRef<HTMLButtonElement>(null);
  const generate = useRef<HTMLButtonElement>(null);
  const previousOperation = useRef(operation);
  useLayoutEffect(() => {
    const finished = previousOperation.current;
    previousOperation.current = operation;
    if (!operation && (finished === "save" || finished === "code")) {
      const target = finished === "code" ? generate.current : verify.current;
      target?.focus({ preventScroll: true });
    }
  }, [operation]);

  return (
    <>
      {!settings?.bot_id && !form.canDisconnect && <p>Connect a Mattermost bot to manage Pandbox rooms from chat.</p>}
      {settings ? (
        <form onSubmit={save}>
          {tokenRequired ? (
            <Field label="Mattermost server URL">
              <Input type="url" required value={serverURL} disabled={busy} placeholder="https://chat.example.com"
                data-autofocus onChange={event => edit("serverURL", event.target.value)} />
            </Field>
          ) : (
            <dl className="mattermost-server">
              <dt className="form-field-label">Mattermost server URL</dt>
              <dd>{settings.server_url}</dd>
            </dl>
          )}
          {tokenRequired && <Field label="Bot token">
            <Input type="password" autoComplete="new-password" required value={token} disabled={busy}
              onChange={(event) => edit("token", event.target.value)} />
          </Field>}
          <Field label="Public Pandbox URL">
            <Input type="url" value={publicURL} disabled={busy} required={!settings.detected_public_url}
              data-autofocus={!tokenRequired || undefined} placeholder={settings.detected_public_url || "https://pandbox.example.com"}
              aria-describedby="mattermost-callback-help" onChange={(event) => edit("publicURL", event.target.value)} />
          </Field>
          <small id="mattermost-callback-help">Used for button callbacks.</small>
          <div className="form-field">
            <Field label="Channel header" htmlFor={channelHeaderID} />
            <Select id={channelHeaderID} label="Channel header" value={channelHeaderMode} disabled={busy}
              display={headerModeOptions.find(option => option.value === channelHeaderMode)?.title}
              getOptions={() => ({ groups: [{ options: headerModeOptions }] })}
              onChange={value => {
                const option = headerModeOptions.find(option => option.value === value);
                if (option) edit("channelHeaderMode", option.value);
              }} />
          </div>
          <Button ref={verify} type="submit" disabled={busy}>{operation === "save" ? "Verifying…" : tokenRequired ? "Verify and save" : "Save settings"}</Button>
        </form>
      ) : error ? (
        <Button onClick={retry}>Retry</Button>
      ) : <p role="status">Loading Mattermost settings…</p>}
      {notice && <p role="status">{notice}</p>}
      {error && <p role="alert">{error}</p>}
      {settings?.bot_id && (
        <section className="integration-owner-binding" aria-labelledby="mattermost-binding-title">
          <h3 id="mattermost-binding-title">Owner binding</h3>
          <BindingCodeAnnouncement ready={Boolean(code) && operation !== "code"} />
          {settings.bound_user_id ? (
            <SettingsRow label="Owner linked" hint={<>Add the bot to a channel and send <code>new</code> to start a session.</>} />
          ) : codeInvalid ? (
            <p role="alert">This code is no longer valid. Generate a new code and send it directly to the bot.</p>
          ) : (
            <OwnerBindingInstructions recipient={`@${settings.bot_username}`} issued={Boolean(code)} />
          )}
          {code && <OwnerBindingCode key={code.code} code={code} />}
          {!settings.bound_user_id && (
            <Button ref={generate} variant="secondary" disabled={busy} onClick={issueCode}>
              {operation === "code" ? "Generating…" : code || codeInvalid ? "Generate a new code" : "Generate code"}
            </Button>
          )}
        </section>
      )}
      {settings?.bot_id && (
        <MattermostAgentOutput form={form} settings={settings} />
      )}
    </>
  );
}

function MattermostAgentOutput({ form, settings }: { form: Form; settings: NonNullable<Form["settings"]> }) {
  const mode = settings.presentation?.author_display ?? "automatic";
  const status = identityStatus[settings.agent_identity_override] ?? identityStatus.not_checked_yet;
  return (
    <>
      <ChatMessageFilter disabledSources={settings.presentation?.disabled_message_sources}
        busy={form.operation !== null} saving={form.operation === "message-filter"}
        error={form.presentationError?.source === "message-filter" ? form.presentationError.text : undefined}
        onChange={disabled_message_sources => void form.savePresentation({ disabled_message_sources })} />
      <AgentOutputSection>
        <RadioChoices appearance="stacked" label="Author display" value={mode} disabled={form.operation !== null}
          options={[
            { value: "automatic", label: "Automatic", hint: <>
              Uses the agent name and avatar when supported. Otherwise adds an author line.
              {mode === "automatic" && <><br /><span role="status">{status}</span></>}
            </> },
            { value: "line", label: "Line in message" },
            { value: "bot_only", label: "Bot only" },
          ]}
          onChange={mode => void form.savePresentation({ author_display: mode })} />
        {form.operation === "presentation" && <p role="status">Saving agent output settings…</p>}
        {form.presentationError?.source === "presentation" && <p role="alert">{form.presentationError.text}</p>}
      </AgentOutputSection>
    </>
  );
}
