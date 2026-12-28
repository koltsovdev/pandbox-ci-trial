import { Select, type SelectOption } from "../../ui/Select";

type Setting<T extends string> = Pick<SelectOption, "description"> & { value: T; label: string };

/** A quiet setting: its name and its value share one full-width row. */
export function SettingSelect<T extends string>({ label, value, options, disabled, onChange }: {
  label: string; value: T; options: readonly Setting<T>[]; disabled?: boolean; onChange: (value: T) => void;
}) {
  return <Select className="design-setting" label={label} value={value} disabled={disabled} fitViewport
    display={<><span aria-hidden="true">{label}</span><span>{options.find(option => option.value === value)?.label}</span></>}
    getOptions={() => ({ groups: [{ options: options.map(({ value, label, description }) => ({ value, title: label, description })) }] })}
    onChange={next => onChange(next as T)} />;
}
