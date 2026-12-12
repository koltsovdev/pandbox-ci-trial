/// <reference types="vite/client" />
import { Button } from "../../ui/Button";
import { DialogActions } from "../../ui/DialogActions";
import { EditableIcon } from "../../ui/EditableIcon";
import { SavedCredential, type SavedCredentialProps } from "../../ui/SavedCredential";
import { IconUpload } from "../../ui/IconUpload";
import { useLayoutEffect, useRef, useState, type ReactNode } from "react";
import { api } from "../../api";
import { agentBadgeURL } from "../../agents";
import { useAccess } from "../auth/useProtectedRead";
import { IntegrationDialog } from "./IntegrationDialog";
import { useIntegrationIcons } from "./IntegrationIcons";
import github from "./service-icons/github.svg";
import openai from "./service-icons/openai.png";
import mattermost from "./service-icons/mattermost.svg";
import telegram from "./service-icons/telegram.svg";
import "./services.css";

const services = {
  github: { name: "GitHub", purpose: "Source repositories", mark: github },
  gitlab: { name: "GitLab", purpose: "Source repositories", mark: `${import.meta.env.BASE_URL}service-icons/gitlab.svg` },
  claude: { name: "Claude Code", purpose: "Coding agent", mark: agentBadgeURL("claude") },
  codex: { name: "Codex", purpose: "Coding agent", mark: agentBadgeURL("codex") },
  openai: { name: "OpenAI API", purpose: "Voice transcription", mark: openai },
  mattermost: { name: "Mattermost", purpose: "Sandbox controls from chat", mark: mattermost },
  telegram: { name: "Telegram", purpose: "Sandbox controls from chat", mark: telegram },
};

export type ConnectionStatus = {
  label: string;
  tone: "connected" | "neutral" | "alert" | "pending";
};

interface Props {
  provider: keyof typeof services;
  status: string;
  tone?: ConnectionStatus["tone"];
  dialogStatus?: ConnectionStatus;
  description?: string;
  action: string;
  onAction?: () => void;
  onOpenChange?: (open: boolean) => void;
  opensDialog?: boolean;
  canEditIcon?: boolean;
  busy?: boolean;
  savedCredential?: SavedCredentialProps;
  disconnect?: { pending: boolean; error?: string; clearError: () => void; run: () => Promise<boolean> };
  children: ReactNode;
}

export function ServiceConnection({ provider, status, tone = "neutral", dialogStatus, description, action, onAction, onOpenChange, opensDialog = true, canEditIcon = false, busy, savedCredential, disconnect, children }: Props) {
  const ready = useAccess().phase === "ready";
  const [opened, setOpened] = useState(false);
  const [iconEditor, setIconEditor] = useState<"open" | "closed" | null>(null);
  const [confirmDisconnect, setConfirmDisconnect] = useState(false);
  const disconnectButton = useRef<HTMLButtonElement>(null);
  const restoreDisconnectFocus = useRef(false);
  const confirmation = confirmDisconnect && disconnect;
  useLayoutEffect(() => {
    if (!confirmDisconnect && restoreDisconnectFocus.current) {
      disconnectButton.current?.focus({ preventScroll: true });
      restoreDisconnectFocus.current = false;
    }
  }, [confirmDisconnect]);
  const icons = useIntegrationIcons();
  const iconService = provider === "telegram" ? undefined : provider;
  const slot = iconService ? icons?.slots[iconService] : undefined;
  const showDialog = (open: boolean) => {
    setOpened(open);
    onOpenChange?.(open);
  };
  const close = () => {
    setIconEditor(null);
    showDialog(false);
  };
  const cancelDisconnect = () => {
    restoreDisconnectFocus.current = true;
    disconnect?.clearError();
    setConfirmDisconnect(false);
  };
  const { name, purpose, mark } = services[provider];
  const iconURL = slot?.url || mark;
  const iconClass = `service-icon service-icon-${provider}`;
  const paperBackground = !slot?.custom && ["github", "mattermost", "telegram"].includes(provider);
  const icon = <img className={iconClass} data-custom={slot?.custom || undefined} data-paper={paperBackground || undefined}
    src={iconURL} width={32} height={32} alt="" />;
  // Keep the trigger in this Manage session once it has opened the editor.
  // A provider refresh may change the row action, but focus still returns here.
  const editableIcon = icons && iconService && (canEditIcon || iconEditor !== null)
    ? <EditableIcon label={`Edit ${name} icon`} disabled={busy} onClick={() => setIconEditor("open")}>{icon}</EditableIcon>
    : icon;
  return (
    <li className="service-row" data-service={provider}>
      {icon}
      <div className="service-identity"><h3>{name}</h3><p>{purpose}</p></div>
      <span className="service-status" data-tone={tone} title={description}>{status}</span>
      <div className="service-action">
        <Button
          type="button"
          variant="secondary"
          className="service-action-button"
          aria-label={`${action} ${name}`}
          aria-haspopup={opensDialog ? "dialog" : undefined}
          onClick={() => {
            if (opensDialog) showDialog(true);
            onAction?.();
          }}
        >
          {action}
        </Button>
        {savedCredential && !opensDialog && <Button type="button" variant="secondary" className="service-action-button"
          aria-label={`Manage ${name}`} aria-haspopup="dialog" disabled={busy} onClick={() => showDialog(true)}>Manage</Button>}
      </div>
      <IntegrationDialog
        opened={ready && opened}
        onCancel={confirmation ? cancelDisconnect : close}
        busy={busy}
        title={confirmation ? `Disconnect ${name}?` : <>{editableIcon}<span>{name}</span></>}
        titleLabel={confirmation ? undefined : name}
        className={confirmation ? "service-dialog service-confirmation-dialog" : "service-dialog"}
        withCloseButton={!confirmation}
      >
        {confirmation ? <DisconnectConfirmation pending={confirmation.pending} error={confirmation.error}
          disabled={provider === "mattermost" ? confirmation.pending : busy} focusConfirmOnError={provider === "mattermost"}
          onCancel={cancelDisconnect} onConfirm={async () => {
            if (await confirmation.run()) {
              setConfirmDisconnect(false);
              close();
            }
          }} /> : <div className="integration-card service-content" data-integration={provider}>
          <span className="connection" data-tone={dialogStatus?.tone ?? tone}>{dialogStatus?.label ?? status}</span>
          {savedCredential && <SavedCredential {...savedCredential}
            {...(disconnect && { disconnectRef: disconnectButton, onDisconnect: () => setConfirmDisconnect(true) })} />}
          {children}
          {provider !== "mattermost" && <small className="service-credentials-note">
            {provider === "openai" ? "The API key is encrypted and stays in Pandbox."
              : provider === "telegram" ? "The bot token is encrypted and stays in Pandbox."
                : "Credentials are encrypted and made available only in selected sandboxes."}
          </small>}
        </div>}
      </IntegrationDialog>
      {icons && iconService && <IconUpload
        name={name}
        url={iconURL}
        paperBackground={paperBackground}
        opened={ready && iconEditor === "open"}
        onCancel={() => setIconEditor("closed")}
        custom={slot?.custom ?? false}
        available={ready && slot !== undefined}
        loadError={icons.error}
        publicImage={provider === "claude" || provider === "codex"}
        onReload={icons.reload}
        onUpload={async file => { icons.update(await api.uploadIntegrationIcon(iconService, file)); }}
        onReset={async () => { icons.update(await api.resetIntegrationIcon(iconService)); }}
      />}
    </li>
  );
}

function DisconnectConfirmation({ pending, error, disabled, focusConfirmOnError, onCancel, onConfirm }: {
  pending: boolean;
  error?: string;
  disabled?: boolean;
  focusConfirmOnError: boolean;
  onCancel: () => void;
  onConfirm: () => void;
}) {
  const cancel = useRef<HTMLButtonElement>(null);
  const confirm = useRef<HTMLButtonElement>(null);
  useLayoutEffect(() => {
    if (focusConfirmOnError && !pending) (error ? confirm.current : cancel.current)?.focus({ preventScroll: true });
  }, [error, focusConfirmOnError, pending]);
  return (
    <div className="integration-disconnect-confirmation">
      <p>Pandbox will remove the saved bot token and owner binding. You must link the owner again after reconnecting. Existing rooms will remain.</p>
      {error && <p role="alert">{error}</p>}
      <DialogActions>
        <Button ref={cancel} appearance="dialog" variant="cancel" data-autofocus={!focusConfirmOnError || undefined} disabled={disabled} onClick={onCancel}>Cancel</Button>
        <Button ref={confirm} variant="danger" disabled={disabled} onClick={onConfirm}>{pending ? "Disconnecting…" : "Disconnect"}</Button>
      </DialogActions>
    </div>
  );
}
