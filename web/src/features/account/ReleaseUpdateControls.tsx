import { useId } from "react";
import { Button, ButtonLink } from "../../ui/Button";
import { CopyableCode } from "../../ui/CopyableCode";
import { Notice } from "../../ui/Notice";
import { SettingsGroup } from "../../ui/SettingsGroup";
import { SettingsRow } from "../../ui/SettingsRow";
import { Switch } from "../../ui/Switch";
import { useReleaseUpdates } from "./ReleaseUpdatesProvider";

export function ReleaseUpdateNotice({ onDetails }: { onDetails: () => void }) {
  const { settings } = useReleaseUpdates();
  if (!settings?.supported || !settings.available || !settings.enabled) return null;
  return <Notice action={<Button appearance="compact" variant="secondary" onClick={onDetails}>Release details</Button>}>
    Version {settings.available.version} is available. You have {settings.installed_version}.
  </Notice>;
}

export function ReleaseUpdateSettings() {
  const { settings, busy, error, setEnabled } = useReleaseUpdates();
  const input = useId();
  if (!settings?.supported) return null;
  const available = settings.enabled ? settings.available : undefined;
  return <section aria-labelledby="account-release-updates-title">
    <h3 id="account-release-updates-title">Updates</h3>
    <SettingsGroup>
      <SettingsRow label="Check for updates" labelFor={input} hintID={input + "-hint"}
        hint="The Manager checks public releases on GitHub about every six hours. GitHub receives your server’s IP address.">
        <Switch id={input} aria-describedby={input + "-hint"} checked={settings.enabled} disabled={busy}
          onChange={event => setEnabled(event.currentTarget.checked)} />
      </SettingsRow>
      <SettingsRow label="Installed version"><code>{settings.installed_version}</code></SettingsRow>
      {available && <>
        <SettingsRow label={`Version ${available.version} is available`} hint="Run the update command on your Pandbox host.">
          <ButtonLink href={available.notes_url} target="_blank" rel="noreferrer">Release notes</ButtonLink>
        </SettingsRow>
        <CopyableCode key={available.command} value={available.command} label="Copy update command" />
      </>}
      {error && <SettingsRow label={<span role="alert">{error}</span>} />}
    </SettingsGroup>
  </section>;
}
