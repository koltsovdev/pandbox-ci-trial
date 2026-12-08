import { useLayoutEffect, useRef, type ReactNode } from "react";
import type { ChatBindingCode } from "../../api";
import { Button } from "../../ui/Button";
import { DateTime } from "../../ui/DateTime";
import { useCopyText } from "../../ui/useCopyText";

export function OwnerBindingInstructions({ recipient, issued }: { recipient: ReactNode; issued: boolean }) {
  return <p>{issued ? <>Send this code to {recipient} in a private message. The bot will reply when your account is linked.</>
    : <>Generate a code, then send it to {recipient} in a private message.</>}</p>;
}

export function BindingCodeAnnouncement({ ready }: { ready: boolean }) {
  return <span className="integration-binding-announcement" role="status">{ready ? "Binding code ready" : ""}</span>;
}

export function OwnerBindingCode({ code, primaryAction }: { code: ChatBindingCode; primaryAction?: ReactNode }) {
  const panel = useRef<HTMLDivElement>(null);
  useLayoutEffect(() => { panel.current?.scrollIntoView?.({ block: "nearest" }); }, []);
  const displayCode = code.code.replace(/^([0-9]{3})([0-9]{3})$/, "$1 $2");
  const { copyTarget, copyStatus, copy } = useCopyText<HTMLElement>(displayCode);

  const copyButton = <Button variant="secondary" onClick={() => void copy()}>Copy code</Button>;
  return <div className="integration-binding-code" ref={panel}>
    <div className="integration-binding-code-value">
      <code ref={copyTarget} tabIndex={-1}>{displayCode}</code>
      {!primaryAction && copyButton}
    </div>
    {primaryAction && <div className="integration-binding-code-actions">
      {primaryAction}
      {copyButton}
    </div>}
    <small>Expires at <DateTime value={code.expires_at} style="time" seconds={false} showZone={false} />.</small>
    {copyStatus && <small role="status">{copyStatus === "copied" ? "Copied to clipboard." : "Select the code to copy it."}</small>}
  </div>;
}
