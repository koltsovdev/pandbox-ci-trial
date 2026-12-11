import { useId, useLayoutEffect, useRef, useState } from "react";
import type { TelegramStatusCardMode } from "../../api";
import { Button, ButtonLink } from "../../ui/Button";
import { DialogActions } from "../../ui/DialogActions";
import { Field } from "../../ui/Field";
import { Input } from "../../ui/Input";
import { RadioChoices } from "../../ui/RadioChoices";
import { Select, type SelectOption } from "../../ui/Select";
import { SettingsGroup } from "../../ui/SettingsGroup";
import { Switch } from "../../ui/Switch";
import { SettingsRow } from "../../ui/SettingsRow";
import { AgentOutputSection } from "./AgentOutputSection";
import { ChatMessageFilter } from "./ChatMessageFilter";
import { BindingCodeAnnouncement, OwnerBindingCode, OwnerBindingInstructions } from "./OwnerBindingCode";
import { ServiceConnection, type ConnectionStatus } from "./ServiceConnection";
import { useTelegramSettings } from "./useTelegramSettings";

const telegramAuthorChoices = [
  { value: "line", label: "Line in message" },
  { value: "bot_only", label: "Bot only" },
] as const;

const statusCardModes: (SelectOption & { value: TelegramStatusCardMode })[] = [
  { value: "off", title: "Off", description: "Pandbox unpins its status card. The card stays in the chat history." },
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

type Form = ReturnType<typeof useTelegramSettings>;

function connectionStatus({ settings, error, operation }: Form): ConnectionStatus {
  if (operation) return { label: "Working…", tone: "pending" };
  if (settings?.poll_problem) return { label: "Updates paused", tone: "alert" };
  if (settings?.bot_id) return { label: "Connected", tone: "connected" };
  if (settings) return { label: "Not connected", tone: "neutral" };
  if (error) return { label: "Unavailable", tone: "alert" };
  return { label: "Checking…", tone: "pending" };
}

export function TelegramSettings() {
  const [open, setOpen] = useState(false);
  const form = useTelegramSettings(open);
  const { settings, operation } = form;
  const status = connectionStatus(form);
  const ownerUnlinked = status.tone === "connected" && !settings?.bound_user_id;

  return (
    <ServiceConnection provider="telegram"
      status={ownerUnlinked ? "Owner not linked" : status.label} tone={ownerUnlinked ? "neutral" : status.tone}
      dialogStatus={status} action={settings?.bot_id ? "Manage" : "Connect"} onOpenChange={setOpen}
      busy={operation !== null}
      savedCredential={settings?.bot_id ? {
        detail: <>Verified bot <TelegramBot username={settings.bot_username} /></>,
        lastContact: settings.token_last_used_at ? { label: "Last used", value: settings.token_last_used_at } : undefined,
        disabled: operation !== null,
      } : undefined}
      disconnect={{ pending: operation === "disconnect", error: form.error?.source === "disconnect" ? form.error.text : undefined,
        clearError: form.clearDisconnectError, run: form.disconnect }}>
      {settings?.bot_id ? (
        <TelegramConnected form={form} settings={settings} />
      ) : settings ? <TelegramConnect form={form} /> : (
        <div className="telegram-section">
          {form.error ? <>
            <p role="alert">{form.error.text}</p>
            <Button variant="secondary" onClick={form.retry}>Retry</Button>
          </> : <p role="status">Loading Telegram settings…</p>}
        </div>
      )}
    </ServiceConnection>
  );
}

function TelegramConnect({ form }: { form: Form }) {
  const [token, setToken] = useState("");
  const verify = useRef<HTMLButtonElement>(null);
  const error = form.error?.text;
  useLayoutEffect(() => {
    if (error && !form.operation) verify.current?.focus({ preventScroll: true });
  }, [error, form.operation]);
  return (
    <form className="telegram-connect" onSubmit={event => {
      event.preventDefault();
      void form.save(token);
    }}>
      <p>Connect a Telegram bot to use Pandbox rooms in direct messages and groups.</p>
      <Field label="Bot token">
        <Input type="password" autoComplete="new-password" required value={token} maxLength={512}
          disabled={form.operation !== null} data-autofocus onChange={event => setToken(event.target.value)} />
      </Field>
      {error && <p role="alert">{error}</p>}
      <DialogActions>
        <Button ref={verify} type="submit" disabled={form.operation !== null || !token.trim()}>
          {form.operation === "save" ? "Verifying…" : "Verify and save"}
        </Button>
      </DialogActions>
    </form>
  );
}

function TelegramConnected({ form, settings }: { form: Form; settings: NonNullable<Form["settings"]> }) {
  const modeID = useId();
  const hintID = useId();
  const bindingID = useId();
  const thinkingID = useId();
  const generate = useRef<HTMLButtonElement>(null);
  const previousOperation = useRef(form.operation);
  const linked = Boolean(settings.bound_user_id);
  const busy = form.operation !== null;
  const bot = <TelegramBot username={settings.bot_username} />;
  const botURL = telegramBotURL(settings.bot_username);

  useLayoutEffect(() => {
    const finished = previousOperation.current;
    previousOperation.current = form.operation;
    if (!busy && finished === "code") generate.current?.focus({ preventScroll: true });
  }, [busy, form.operation]);

  return (
    <>
      {(settings.poll_problem || form.operation === "retry-polling" || form.error?.source === "retry-polling") && (
        <div className="telegram-poll-recovery">
          {settings.poll_problem && <p role="alert">{settings.poll_problem}</p>}
          {form.error?.source === "retry-polling" && <p role="alert">{form.error.text}</p>}
          <Button variant="secondary" disabled={busy} onClick={() => void form.retryPolling()}>
            {form.operation === "retry-polling" ? "Retrying…" : "Retry"}
          </Button>
        </div>
      )}
      {form.error?.source === "read" && <p role="alert">{form.error.text}</p>}
      <section className="integration-owner-binding" aria-labelledby={bindingID}>
        <h3 id={bindingID}>Owner binding</h3>
        {linked ? (
          <SettingsRow label={<span role="status">Owner linked</span>}
            hint={<>Send a message to {bot}, or add the bot to a group and send a message there.</>} />
        ) : (
          <>
            <BindingCodeAnnouncement ready={Boolean(form.code) && form.operation !== "code"} />
            {form.code && botURL
              ? <p>Open the bot, paste the code and send it. The bot will reply when your account is linked.</p>
              : <OwnerBindingInstructions recipient={bot} issued={Boolean(form.code)} />}
            {form.code && <OwnerBindingCode key={form.code.code} code={form.code} primaryAction={botURL &&
              <ButtonLink href={botURL} target="_blank" rel="noopener noreferrer">
                Open @{settings.bot_username} in Telegram
              </ButtonLink>} />}
            {form.error?.source === "code" ? <p role="alert">{form.error.text}</p>
              : form.codeInvalid ? <p role="alert">This code is no longer valid. Generate a new code.</p>
                : !settings.polling && !settings.poll_problem ? <small role="status">Waiting for the bot to receive updates…</small> : null}
            <Button ref={generate} variant="secondary" disabled={busy || !settings.polling} onClick={form.issue}>
              {form.operation === "code" ? "Generating…" : form.code || form.codeInvalid ? "Generate a new code" : "Generate code"}
            </Button>
          </>
        )}
      </section>
      <section className="telegram-section" aria-labelledby={modeID + "-label"}>
        <Field id={modeID + "-label"} label="Pinned status card" htmlFor={modeID} />
        <Select id={modeID} label="Pinned status card" describedBy={hintID} value={settings.status_card_mode} disabled={busy}
          display={statusCardModes.find(option => option.value === settings.status_card_mode)?.title}
          getOptions={() => ({ groups: [{ options: statusCardModes }] })}
          onChange={value => {
            const mode = statusCardModes.find(option => option.value === value)?.value;
            if (mode && mode !== settings.status_card_mode) void form.saveMode(mode);
          }} />
        <small id={hintID}>The bot must be an administrator with permission to pin messages in the group.</small>
        {settings.status_card_mode !== "off" && settings.status_card_pin_unavailable && (
          <p role="alert">Pandbox cannot pin the status card in a linked group. Give the bot permission to pin messages in that group.</p>
        )}
        {form.operation === "status-card" && <p role="status">Saving pinned status card setting…</p>}
        {form.error?.source === "status-card" && <p role="alert">{form.error.text}</p>}
      </section>
      <ChatMessageFilter disabledSources={settings.presentation?.disabled_message_sources}
        busy={busy} saving={form.operation === "message-filter"}
        error={form.error?.source === "message-filter" ? form.error.text : undefined}
        onChange={disabled_message_sources => void form.savePresentation({ disabled_message_sources })} />
      <AgentOutputSection>
        <SettingsGroup>
          <SettingsRow label="Thinking details" labelFor={thinkingID}
            hint="Show the details of each Thinking chain." hintID={thinkingID + "-hint"}>
            <Switch id={thinkingID} aria-describedby={thinkingID + "-hint"} checked={settings.presentation?.thinking_details ?? true} disabled={busy}
              onChange={event => void form.savePresentation({ thinking_details: event.target.checked })} />
          </SettingsRow>
        </SettingsGroup>
        <RadioChoices appearance="stacked" label="Author display" options={telegramAuthorChoices}
          value={settings.presentation?.author_display === "bot_only" ? "bot_only" : "line"}
          disabled={busy} onChange={value => void form.savePresentation({ author_display: value })} />
        {form.operation === "presentation" && <p role="status">Saving agent output settings…</p>}
        {form.error?.source === "presentation" && <p role="alert">{form.error.text}</p>}
      </AgentOutputSection>
      <p className="telegram-group-note">Group replies are visible to everyone. {settings.privacy_off
        ? "Make the bot an administrator for reliable membership checks."
        : "Make the bot an administrator so it can receive group messages with privacy mode enabled."}</p>
    </>
  );
}

function telegramBotURL(username: string) {
  return /^[A-Za-z0-9_]+$/.test(username) ? `https://t.me/${username}` : undefined;
}

function TelegramBot({ username }: { username: string }) {
  const mention = `@${username}`;
  const url = telegramBotURL(username);
  return url
    ? <a href={url} target="_blank" rel="noopener noreferrer">{mention}</a>
    : mention;
}
