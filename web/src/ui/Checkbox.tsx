import { useLayoutEffect, useRef, type ComponentPropsWithoutRef, type ReactNode } from "react";
import "./Checkbox.css";

type CheckboxProps = Omit<ComponentPropsWithoutRef<"input">, "type" | "children"> & {
  label: ReactNode;
  indeterminate?: boolean;
};

export function Checkbox({ label, indeterminate = false, className, ...props }: CheckboxProps) {
  const input = useRef<HTMLInputElement>(null);
  useLayoutEffect(() => {
    if (input.current) input.current.indeterminate = indeterminate;
  }, [indeterminate]);

  return (
    <label className={["form-checkbox", className].filter(Boolean).join(" ")}>
      <input {...props} ref={input} type="checkbox" />
      {label}
    </label>
  );
}

export function CheckboxMark({ checked }: { checked: boolean }) {
  return <span className="form-checkbox-mark" aria-hidden="true" data-checked={checked || undefined} />;
}
