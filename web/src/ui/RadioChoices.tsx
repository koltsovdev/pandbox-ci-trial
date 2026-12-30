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

export function RadioChoices<T extends string>({ label, value, options, disabled, busy, appearance = "popover", onChange }: {
  label: string;
  value: T | undefined;
  options: readonly RadioOption<T>[];
  disabled?: boolean;
  busy?: boolean;
  appearance?: "popover" | "settings" | "stacked";
  onChange: (value: T) => void;
}) {
  const name = useId();
  const unavailable = disabled || busy;
  const inputProps = (option: RadioOption<T>) => ({
    type: "radio", name, value: option.value, checked: value === option.value,
    disabled: unavailable || option.disabled, onChange: () => onChange(option.value),
  });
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
