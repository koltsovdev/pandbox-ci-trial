import type { ComponentPropsWithoutRef, ReactNode } from "react";
import "./SettingsRow.css";

type SettingsRowProps = ComponentPropsWithoutRef<"div"> & {
  as?: "div" | "summary";
  label: ReactNode;
  labelFor?: string;
  labelID?: string;
  hint?: ReactNode;
  hintID?: string;
  detail?: ReactNode;
};

export function SettingsRow({
  as: Row = "div", label, labelFor, labelID, hint, hintID, detail, className, children, ...props
}: SettingsRowProps) {
  const text = <><strong id={labelID}>{label}</strong>{hint && <span id={hintID}>{hint}</span>}{detail}</>;
  return (
    <Row {...props} className={["account-row", className].filter(Boolean).join(" ")}>
      {labelFor
        ? <label className="account-row-copy" htmlFor={labelFor}>{text}</label>
        : <span className="account-row-copy">{text}</span>}
      {children}
    </Row>
  );
}
