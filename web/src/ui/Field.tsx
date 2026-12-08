import type { ComponentPropsWithoutRef, ReactNode } from "react";
import "./Field.css";

type FieldProps = ComponentPropsWithoutRef<"label"> & { label: ReactNode; unstyled?: boolean };

export function Field({ label, children, className, unstyled = false, ...props }: FieldProps) {
  return (
    <label {...props} className={unstyled ? className : ["form-field", className].filter(Boolean).join(" ")}>
      {unstyled ? label : <span className="form-field-label">{label}</span>}
      {children}
    </label>
  );
}
