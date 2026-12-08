import { useEffect, useId, useRef, useState, type ChangeEvent, type ClipboardEvent, type MouseEvent, type ReactNode } from "react";
import { Field } from "./Field";
import { Input, type InputProps } from "./Input";
import "./CodeField.css";

const codeLength = 6;
const digits = (value: string) => value.replace(/[^0-9]/g, "");

type CodeFieldProps = Omit<InputProps, "type" | "value" | "defaultValue"> & {
  label: ReactNode;
  value: string;
  recovery?: boolean;
};

export function CodeField({ label, recovery = false, unstyled, value, ...props }: CodeFieldProps) {
  const labelId = useId();
  const slots = useRef<HTMLSpanElement>(null);
  const [selection, setSelection] = useState<{ start: number; end: number } | null>(null);
  const [invalid, setInvalid] = useState(false);

  useEffect(() => setInvalid(false), [recovery]);

  function readSelection(field: HTMLInputElement) {
    const start = field.selectionStart ?? 0;
    setSelection({ start, end: field.selectionEnd ?? start });
  }

  function handleChange(event: ChangeEvent<HTMLInputElement>) {
    const field = event.currentTarget;
    if (!recovery) {
      const next = digits(field.value).slice(0, codeLength);
      if (field.value !== next) {
        const caret = digits(field.value.slice(0, field.selectionStart ?? 0)).length;
        field.value = next;
        field.setSelectionRange(caret, caret);
      }
      setInvalid(false);
      readSelection(field);
    }
    props.onChange?.(event);
  }

  function handlePaste(event: ClipboardEvent<HTMLInputElement>) {
    props.onPaste?.(event);
    if (event.defaultPrevented || recovery) return;
    event.preventDefault();
    const pasted = digits(event.clipboardData.getData("text/plain"));
    if (!pasted || pasted.length > codeLength) return;

    const field = event.currentTarget;
    const fullCode = pasted.length === codeLength;
    const start = fullCode ? 0 : field.selectionStart ?? 0;
    const end = fullCode ? field.value.length : field.selectionEnd ?? start;
    const incoming = pasted.slice(0, codeLength - (field.value.length - (end - start)));
    field.setRangeText(incoming, start, end, "end");
    field.dispatchEvent(new InputEvent("input", { bubbles: true, inputType: "insertFromPaste", data: incoming }));
    readSelection(field);
  }

  function handleClick(event: MouseEvent<HTMLInputElement>) {
    props.onClick?.(event);
    if (event.defaultPrevented || event.detail !== 1 || event.shiftKey || !slots.current) return;
    const field = event.currentTarget;
    const index = Array.from(slots.current.children).findIndex(cell => event.clientX < cell.getBoundingClientRect().right);
    const caret = index < 0 ? field.value.length : Math.min(index, field.value.length);
    field.setSelectionRange(caret, Math.min(caret + 1, field.value.length));
    readSelection(field);
  }

  return (
    <Field label={<span id={labelId}>{label}</span>} unstyled={unstyled}>
      <span className={recovery ? undefined : "auth-code-field"}>
        {!recovery && (
          <span className="auth-code-slots" ref={slots} aria-hidden="true">
            {Array.from({ length: codeLength }, (_, index) => {
              const digit = value[index] ?? "";
              const current = selection && selection.start === selection.end && index === Math.min(selection.start, codeLength - 1);
              const selected = selection && index >= selection.start && index < selection.end;
              return (
                <span key={index} className="auth-code-cell" data-filled={digit ? "" : undefined} data-current={current ? "" : undefined} data-selected={selected ? "" : undefined}>
                  <span key={digit}>{digit}</span>
                </span>
              );
            })}
          </span>
        )}
        <Input
          {...props}
          unstyled={unstyled}
          type="text"
          value={value}
          inputMode={recovery ? "text" : "numeric"}
          autoComplete={recovery ? "off" : "one-time-code"}
          required={recovery ? props.required : true}
          pattern={recovery ? props.pattern : `[0-9]{${codeLength}}`}
          aria-labelledby={props["aria-labelledby"] ?? (props["aria-label"] ? undefined : labelId)}
          aria-invalid={props["aria-invalid"] ?? ((!recovery && invalid) || undefined)}
          onChange={handleChange}
          onFocus={event => { readSelection(event.currentTarget); props.onFocus?.(event); }}
          onSelect={event => { readSelection(event.currentTarget); props.onSelect?.(event); }}
          onKeyUp={event => { readSelection(event.currentTarget); props.onKeyUp?.(event); }}
          onBlur={event => { setSelection(null); props.onBlur?.(event); }}
          onInvalid={event => { setInvalid(true); props.onInvalid?.(event); }}
          onClick={handleClick}
          onPaste={handlePaste}
        />
      </span>
    </Field>
  );
}
