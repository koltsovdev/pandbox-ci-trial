import type { ReactNode, Ref } from "react";
import { Button } from "./Button";
import { DateTime } from "./DateTime";
import "./SavedCredential.css";

export type SavedCredentialProps = {
  detail?: ReactNode;
  lastContact?: { label: "Last checked" | "Last used"; value: string };
  onDisconnect?: () => void;
  disconnectRef?: Ref<HTMLButtonElement>;
  disabled?: boolean;
  disconnecting?: boolean;
};

export function SavedCredential({ detail, lastContact, onDisconnect, disconnectRef, disabled, disconnecting }: SavedCredentialProps) {
  return (
    <div className="saved-credential">
      <div className="saved-credential-copy">
        <strong>Credentials saved</strong>
        {detail && <small>{detail}</small>}
        {lastContact && <small>{lastContact.label} <DateTime value={lastContact.value} seconds={false} showZone={false} /></small>}
      </div>
      {onDisconnect && <Button ref={disconnectRef} type="button" appearance="compact" variant="danger" className="saved-credential-disconnect"
        disabled={disabled || disconnecting} onClick={onDisconnect}>
        {disconnecting ? "Disconnecting…" : "Disconnect"}
      </Button>}
    </div>
  );
}
