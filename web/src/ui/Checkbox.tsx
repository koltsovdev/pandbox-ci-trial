import { useLayoutEffect, useRef, type ComponentPropsWithoutRef, type ReactNode, type RefObject } from "react";
import "./Checkbox.css";

type CheckboxProps = Omit<ComponentPropsWithoutRef<"input">, "type" | "children"> & {
  label: ReactNode;
  indeterminate?: boolean;
  inputRef?: RefObject<HTMLInputElement | null>;
};

export function Checkbox({ label, indeterminate = false, inputRef, className, title, ...props }: CheckboxProps) {
  const own = useRef<HTMLInputElement>(null);
  const input = inputRef ?? own;
  useLayoutEffect(() => {
    if (input.current) input.current.indeterminate = indeterminate;
  }, [input, indeterminate]);

  return (
    <label className={["form-checkbox", className].filter(Boolean).join(" ")} title={title}>
      <input {...props} ref={input} type="checkbox" />
      {label}
    </label>
  );
}

export function CheckboxMark({ checked }: { checked: boolean }) {
  return <span className="form-checkbox-mark" aria-hidden="true" data-checked={checked || undefined} />;
}
