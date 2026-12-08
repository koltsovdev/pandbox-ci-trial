import { IconMoon, IconSun } from "@tabler/icons-react";
import { Button } from "../../ui/Button";
import { RadioChoices } from "../../ui/RadioChoices";
import { SettingsGroup } from "../../ui/SettingsGroup";
import { SettingsRow } from "../../ui/SettingsRow";
import { useOwnerTheme } from "./OwnerThemeProvider";
import "./theme-controls.css";

export function AppearanceSettings() {
  const { theme, sandboxNameStyle, available, busy, save, saveSandboxNameStyle } = useOwnerTheme();
  return <section aria-labelledby="account-appearance-title">
    <h3 id="account-appearance-title">Appearance</h3>
    <SettingsGroup>
      <SettingsRow label="Theme" hint={!available ? "Theme settings are unavailable." : undefined}>
        <RadioChoices label="Theme" appearance="settings" value={theme}
          options={[{ value: "dark", label: "Dark" }, { value: "light", label: "Light" }]}
          disabled={!available} busy={busy} onChange={save} />
      </SettingsRow>
      <SettingsRow label="Sandbox name">
        <RadioChoices label="Sandbox name" appearance="settings" value={sandboxNameStyle}
          options={[{ value: "badge", label: "Badge" }, { value: "text", label: "Text" }]}
          disabled={!available} busy={busy} onChange={saveSandboxNameStyle} />
      </SettingsRow>
    </SettingsGroup>
  </section>;
}

export function ThemeToggle() {
  const { theme, available, busy, save } = useOwnerTheme();
  const next = theme === "dark" ? "light" : "dark";
  const label = `Switch to ${next} theme`;
  return <Button appearance="icon" variant="secondary" className="theme-toggle"
    aria-label={label} title={label} disabled={!available || busy} aria-busy={busy}
    onClick={() => save(next)}>
    {next === "light" ? <IconSun size={18} aria-hidden /> : <IconMoon size={18} aria-hidden />}
  </Button>;
}

export function ThemeStatus() {
  const { busy, error } = useOwnerTheme();
  if (error) return <div className="toast" role="alert">{error}</div>;
  return busy ? <span className="theme-status" role="status">Saving appearance…</span> : null;
}
