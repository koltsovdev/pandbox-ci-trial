import { useState } from "react";
import { api } from "../../api";
import { EditableIcon } from "../../ui/EditableIcon";
import { IconUpload } from "../../ui/IconUpload";
import { useOwnerAvatarSettings } from "./OwnerAvatarProvider";
import "./owner-avatar.css";

export function OwnerAvatar({ username }: { username: string }) {
  const [opened, setOpened] = useState(false);
  const settings = useOwnerAvatarSettings();
  const icon = settings?.avatar;
  const initial = <span className="account-initial" aria-hidden="true">{Array.from(username.trim())[0]?.toUpperCase()}</span>;
  const preview = icon?.url ? <img className="account-initial" src={icon.url} alt="" /> : initial;
  return <div className="account-avatar">
    {settings ? <>
      <EditableIcon label="Change owner avatar" onClick={() => setOpened(true)}>{preview}</EditableIcon>
      <IconUpload
        name="Owner"
        url={icon?.url || undefined}
        fallback={initial}
        opened={settings.ready && opened}
        onCancel={() => setOpened(false)}
        custom={icon?.custom ?? false}
        available={settings.ready && icon !== undefined}
        loadError={settings.error}
        publicImage={false}
        onReload={settings.reload}
        onUpload={async file => { settings.update(await api.uploadIntegrationIcon("owner", file)); }}
        onReset={async () => { settings.update(await api.resetIntegrationIcon("owner")); }}
      />
    </> : preview}
  </div>;
}
