import { Button } from "../../ui/Button";
import { useState } from "react";
import { isAuthInterruption } from "../auth/authOutcome";
import { api, type IntegrationStatus } from "../../api";
import { TokenConnection } from "../../TokenConnection";
import { ClaudeConnection } from "../auth/ClaudeConnection";
import { useCodexConnection, type CodexConnectionAction } from "../auth/codexConnection";
import { OpenAIConnection } from "../voice/OpenAIConnection";
import { MattermostSettings } from "./MattermostSettings";
import { IntegrationIconsProvider } from "./IntegrationIcons";
import { TelegramSettings } from "./TelegramSettings";
import { ServiceConnection } from "./ServiceConnection";

type Props = {
  status: IntegrationStatus;
  onChanged: () => Promise<void>;
  onCodexAction: (action: Exclude<CodexConnectionAction, null>) => void;
};

const actionLabels = { connect: "Connect", reconnect: "Reconnect", resume: "Continue sign-in", check: "Check connection" };

function CodexConnection({ status, onCodexAction, onChanged }: Props) {
  const codex = status.codex_connection;
  const [disconnecting, setDisconnecting] = useState(false);
  const [disconnectError, setDisconnectError] = useState("");
  const credentialsSaved = codex.credentials_saved ?? (codex.state === "connected" || Boolean(codex.last_success_at));
  const { state, action, message } = useCodexConnection(codex);
  const label = codex.reason === "owner_recovering"
    ? "Restoring Codex connection"
    : codex.reason === "owner_recovery_blocked" ? "Codex recovery blocked" : ({
      not_connected: "Not connected",
      checking: "Checking…",
      connected: "Connected",
      unavailable: "Connection unavailable",
      reconnect_required: "Reconnect required",
    }[state ?? "not_connected"] ?? "Not connected");
  const description = codex.recovery_reason ? `Reason: ${codex.recovery_reason}`
    : state === "unavailable" && codex.reason !== "owner_recovery_blocked" ? message : undefined;
  const tone = /blocked|unavailable|required/i.test(label) ? "alert"
    : state === "checking" ? "pending" : state === "connected" ? "connected" : "neutral";

  async function disconnect() {
    setDisconnecting(true);
    setDisconnectError("");
    try {
      await api.disconnectIntegration("codex");
      await onChanged();
    } catch (reason) {
      if (!isAuthInterruption(reason)) {
        await onChanged().catch(() => {});
        setDisconnectError("Could not confirm that Codex was disconnected. Check the status and try again.");
      }
    } finally {
      setDisconnecting(false);
    }
  }

  return (
    <ServiceConnection
      provider="codex"
      status={label}
      tone={tone}
      description={description}
      action={action ? actionLabels[action] : "Manage"}
      canEditIcon={state === "connected" && !action}
      opensDialog={!action || action === "check"}
      onAction={action ? () => onCodexAction(action) : undefined}
      busy={disconnecting}
      savedCredential={credentialsSaved ? {
        lastContact: codex.last_success_at ? { label: "Last checked", value: codex.last_success_at } : undefined,
        onDisconnect: () => void disconnect(),
        disconnecting: disconnecting || codex.reason === "disconnecting",
      } : undefined}
    >
      {description && <p>{description}</p>}
      {credentialsSaved && disconnectError && <p role="alert">{disconnectError}</p>}
      {action && (
        <Button type="button" disabled={disconnecting || codex.reason === "disconnecting"} onClick={() => onCodexAction(action)}>
          {action === "connect" || action === "reconnect" ? `${actionLabels[action]} Codex` : actionLabels[action]}
        </Button>
      )}
    </ServiceConnection>
  );
}

export function IntegrationsPanel(props: Props) {
  const { status, onChanged } = props;
  return (
    <section className="services-design" aria-labelledby="services-title">
      <div className="services-heading"><h2 id="services-title">Services</h2></div>
      <IntegrationIconsProvider><ul className="services-list" aria-label="Service connections" role="list">
        <TokenConnection
          source="github"
          connected={status.github === true}
          connect={api.connectGitHub}
          onChanged={onChanged}
          hint="github.com only. A classic token needs the repo scope (read:org is optional). For a fine-grained token, grant repository permissions Contents: read and write, Pull requests: read and write, Issues: read and write, and Metadata: read."
        />
        <TokenConnection source="gitlab" connected={status.gitlab} connect={api.connectGitLab} onChanged={onChanged} />
        <ClaudeConnection status={status} onChanged={onChanged} />
        <CodexConnection {...props} />
        <OpenAIConnection status={status} onChanged={onChanged} />
        <MattermostSettings />
        <TelegramSettings />
      </ul></IntegrationIconsProvider>
    </section>
  );
}
