import type { ReactNode } from "react";
import { Input, type InputProps } from "./Input";
import "./NumberField.css";

type NumberFieldProps = Omit<InputProps, "type"> & {
  unit?: string;
  action?: ReactNode;
  groupClassName?: string;
};

export function NumberField({ unit, action, groupClassName, className, ...props }: NumberFieldProps) {
  const input = (
    <Input {...props} type="number" className={["account-number-input", className].filter(Boolean).join(" ")} />
  );
  if (!unit && !action) return input;
  return (
    <div className={["ui-number-field", groupClassName].filter(Boolean).join(" ")}>
      {input}
      {unit && <span>{unit}</span>}
      {action}
    </div>
  );
}
