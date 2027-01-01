import { IconUser } from "@tabler/icons-react";
import { useState } from "react";
import { api } from "../../api";
import { EditableIcon } from "../../ui/EditableIcon";
import { IconUpload } from "../../ui/IconUpload";
import { useOwnerAvatarSettings } from "./OwnerAvatarProvider";
import "./owner-avatar.css";

export function OwnerAvatar() {
  const [opened, setOpened] = useState(false);
  const settings = useOwnerAvatarSettings();
  const icon = settings?.avatar;
  const defaultAvatar = <span className="account-initial" aria-hidden="true"><IconUser size={24} stroke={1.65} /></span>;
  const preview = icon?.url ? <img className="account-initial" src={icon.url} alt="" /> : defaultAvatar;
  return <div className="account-avatar">
    {settings ? <>
      <EditableIcon label="Change owner avatar" onClick={() => setOpened(true)}>{preview}</EditableIcon>
      <IconUpload
        name="Owner"
        url={icon?.url || undefined}
        fallback={defaultAvatar}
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
