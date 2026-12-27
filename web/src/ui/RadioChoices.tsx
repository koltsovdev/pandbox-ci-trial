import { useId, type ReactNode } from "react";
import { SettingsGroup } from "./SettingsGroup";
import { SettingsRow } from "./SettingsRow";
import "./RadioChoices.css";

type RadioOption<T extends string> = {
  value: T;
  label: string;
  hint?: ReactNode;
  disabled?: boolean;
};

export function RadioChoices<T extends string>({ label, value, options, disabled, busy, appearance = "popover", fallbackFocus, onChange }: {
  label: string;
  value: T | undefined;
  options: readonly RadioOption<T>[];
  disabled?: boolean;
  busy?: boolean;
  appearance?: "popover" | "settings" | "stacked" | "segments";
  fallbackFocus?: T;
  onChange: (value: T) => void;
}) {
  const name = useId();
  const unavailable = disabled || busy;
  const inputProps = (option: RadioOption<T>) => ({
    type: "radio", name, value: option.value, checked: value === option.value,
    disabled: unavailable || option.disabled, onChange: () => onChange(option.value),
  });
  if (appearance === "segments") {
    const enabled = options.filter(option => !option.disabled);
    const tabStop = enabled.find(option => option.value === value) ??
      enabled.find(option => option.value === fallbackFocus) ?? enabled[0];
    return <div className="ui-radio-choices" data-appearance={appearance} role="radiogroup" aria-label={label}
      aria-busy={busy} aria-disabled={unavailable || undefined}>
      {options.map(option => <button key={option.value} type="button" role="radio"
        aria-checked={option.value === value} tabIndex={option === tabStop ? 0 : -1} disabled={unavailable || option.disabled}
        onClick={() => onChange(option.value)} onKeyDown={event => {
          const direction = event.key === "ArrowLeft" || event.key === "ArrowUp" ? -1
            : event.key === "ArrowRight" || event.key === "ArrowDown" ? 1 : 0;
          if (!direction || unavailable || enabled.length === 0) return;
          event.preventDefault();
          const next = (enabled.indexOf(option) + direction + enabled.length) % enabled.length;
          const group = event.currentTarget.parentElement;
          onChange(enabled[next].value);
          requestAnimationFrame(() => group?.querySelector<HTMLElement>('[aria-checked="true"]')?.focus());
        }}>{option.label}</button>)}
    </div>;
  }
  if (appearance === "stacked") {
    return <fieldset className="ui-radio-choices" data-appearance={appearance} aria-busy={busy} disabled={unavailable}>
      <legend className="form-field-label">{label}</legend>
      <SettingsGroup>
        {options.map(option => {
          const id = `${name}-${option.value}`;
          return <SettingsRow key={option.value} label={option.label} labelFor={id} labelID={id + "-label"} hint={option.hint} hintID={id + "-hint"}>
            <input {...inputProps(option)} id={id} className="ui-radio-choice-control" aria-labelledby={id + "-label"}
              aria-describedby={option.hint ? id + "-hint" : undefined} />
          </SettingsRow>;
        })}
      </SettingsGroup>
    </fieldset>;
  }
  return <div className="ui-radio-choices" data-appearance={appearance} role="radiogroup" aria-label={label}
    aria-busy={busy} aria-disabled={unavailable || undefined}>
    {appearance === "popover" && <div className="ui-radio-choice-label" aria-hidden="true">{label}</div>}
    <div className="ui-radio-choice-row">
      {options.map(option => <label key={option.value}>
        <input {...inputProps(option)} />
        <span>{option.label}</span>
      </label>)}
    </div>
  </div>;
}
