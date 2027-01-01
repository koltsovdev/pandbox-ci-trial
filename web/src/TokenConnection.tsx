import { Button } from "./ui/Button";
import { Field } from "./ui/Field";
import { Input } from "./ui/Input";
import { useEffect, useState, type ReactNode } from "react";
import { api, type RepositorySource } from "./api";
import { isRefusal } from "./httpError";
import { repositorySourceName } from "./features/new-sandbox/RepositorySource";
import { isAuthInterruption } from "./features/auth/authOutcome";
import { ServiceConnection } from "./features/integrations/ServiceConnection";

type Source =
  | { source: RepositorySource; name?: string }
  | { source: "openai"; name: string };

type Props = Source & {
  connected: boolean;
  /** Resolves to an optional note shown after a successful connect. */
  connect: (token: string) => Promise<unknown>;
  onChanged: () => Promise<void>;
  hint?: string;
  fieldLabel?: string;
  description?: ReactNode;
  connectedNote?: (result: unknown) => string;
  connectFailure?: (reason: unknown) => string;
  disconnectFailure?: (reason: unknown) => string;
};

function uncertainDisconnect(name: string) {
  return (reason: unknown) =>
    isRefusal(reason) && reason.message
      ? `${name} was not disconnected: ${reason.message}`
      : `Could not confirm that ${name} was disconnected. Check the status and try again.`;
}

/**
 * One connection card for each token-based integration: GitLab, GitHub and
 * the OpenAI voice key. The secret lives only in this form's state and is
 * cleared after it is saved.
 */
export function TokenConnection(props: Props) {
  const { source, connected, connect, onChanged, hint } = props;
  const name = props.name ?? repositorySourceName(source as RepositorySource);
  const [token, setToken] = useState("");
  const [operation, setOperation] = useState<"connect" | "disconnect" | null>(null);
  const busy = operation !== null;
  const [fault, setFault] = useState<{ operation: NonNullable<typeof operation>; refused: boolean; text: string } | null>(null);
  // The status read afterwards settles an unconfirmed change. It says nothing
  // about a refused one: another tab may have changed the connection.
  const unsettled = fault !== null && (fault.operation === "connect") !== connected;
  const error = fault && (fault.refused || unsettled) ? fault.text : "";
  // Settled once is settled for good: a later change must not bring it back.
  useEffect(() => { if (fault && !fault.refused && !unsettled) setFault(null); }, [fault, unsettled]);
  useEffect(() => { if (connected) setToken(""); }, [connected]);
  const [note, setNote] = useState("");
  const run = async (kind: NonNullable<typeof operation>, action: () => Promise<string | void>, failure: (reason: unknown) => string) => {
    setOperation(kind);
    setFault(null);
    setNote("");
    try {
      setNote((await action()) || "");
      await onChanged();
    } catch (reason) {
      if (isAuthInterruption(reason)) return;
      if (kind === "disconnect" || !isRefusal(reason)) await onChanged().catch(() => {});
      setFault({ operation: kind, refused: isRefusal(reason), text: failure(reason) });
    } finally {
      setOperation(null);
    }
  };
  const connectFailure =
    props.connectFailure ??
    ((reason: unknown) => isRefusal(reason) ? reason.message
      : `Could not confirm that the ${name} token was saved. Check the status and try again.`);
  const label = operation === "connect" ? "Checking…"
    : operation === "disconnect" ? "Disconnecting…"
    : connected ? unsettled ? "Disconnect unconfirmed" : note.startsWith("Saved.") ? "Key saved" : "Connected"
    : unsettled ? /rejected/i.test(error) ? source === "openai" ? "Key rejected" : "Token rejected" : "Could not connect"
    : "Not connected";
  return (
    <ServiceConnection provider={source} status={label} action={connected ? "Manage" : "Connect"} canEditIcon={connected} busy={busy}
      tone={busy ? "pending" : unsettled ? "alert" : label === "Connected" ? "connected" : "neutral"}
      savedCredential={connected ? {
        disconnecting: operation === "disconnect",
        onDisconnect: () => void run("disconnect", () => api.disconnectIntegration(source),
          props.disconnectFailure ?? uncertainDisconnect(name)),
      } : undefined}>
      {props.description}
      {!connected && (
        <form
          onSubmit={(event) => {
            event.preventDefault();
            void run("connect", async () => {
              const result = await connect(token);
              setToken("");
              return props.connectedNote?.(result);
            }, connectFailure);
          }}
        >
          <Field label={props.fieldLabel ?? "Personal access token"}>
            <Input
              type="password"
              data-autofocus
              required
              disabled={busy}
              autoComplete="off"
              value={token}
              onChange={(event) => setToken(event.target.value)}
            />
          </Field>
          {hint && <small>{hint}</small>}
          <Button type="submit" disabled={busy || !token.trim()}>Connect {name}</Button>
        </form>
      )}
      {error && <small role="alert">{error}</small>}
      {note && <small role="status">{note}</small>}
    </ServiceConnection>
  );
}
