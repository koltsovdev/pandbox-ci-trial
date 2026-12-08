import { Button } from "./Button";
import { useCopyText } from "./useCopyText";
import "./CopyableCode.css";

export function CopyableCode({ value, label }: { value: string; label: string }) {
  const { copyTarget, copyStatus, copy } = useCopyText<HTMLElement>(value);

  return <div className="ui-copyable-code">
    <code ref={copyTarget} tabIndex={-1}>{value}</code>
    <div className="ui-copyable-code-actions">
      <Button appearance="compact" variant="secondary" onClick={() => void copy()}>{label}</Button>
      <span role="status">{copyStatus === "copied" ? "Copied to clipboard." : copyStatus === "manual" && "Select the text to copy it."}</span>
    </div>
  </div>;
}
