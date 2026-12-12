import { useLayoutEffect, useRef, useState, type ReactNode, type Ref } from "react";
import { ChevronDownIcon } from "../WorkspaceIcons";
import { InlineTitleEditor, type RenameController } from "./InlineTitleEditor";
import { OptionsMenuItem, OptionsMenuSwitch, OptionsPopover } from "./OptionsPopover";
import "./SessionTitleMenu.css";

type SessionTitleMenuProps = {
  id: string;
  title: string;
  titleRef?: Ref<HTMLSpanElement>;
  rename?: RenameController;
  recap?: { enabled: boolean; busy: boolean; error: string; change: (enabled: boolean) => Promise<void> };
  messenger?: ReactNode;
  filters?: ReactNode;
  filtersActive?: boolean;
  // Renders the read-only "About sandbox" window while the menu has it open.
  about?: (onClose: () => void) => ReactNode;
  deleteAction?: (close: () => void) => ReactNode;
};

export function SessionTitleMenu({ id, title, titleRef, rename, recap, messenger, filters, filtersActive, about, deleteAction }: SessionTitleMenuProps) {
  const editing = rename?.state?.id === id;
  const wasEditing = useRef(false);
  const button = useRef<HTMLButtonElement>(null);
  const [aboutOpen, setAboutOpen] = useState(false);
  useLayoutEffect(() => {
    if (wasEditing.current && !editing && document.activeElement === document.body) button.current?.focus();
    wasEditing.current = editing;
  }, [editing]);

  const text = <span className="session-title-text" ref={titleRef} dir="auto">{title}</span>;
  const heading = (content: ReactNode) => <h1 dir="auto" title={title}>{content}</h1>;
  const canRename = rename && !editing;
  const renderItems = (close: () => void) => <>
    {canRename && <OptionsMenuItem disabled={rename.busy} onClick={() => { close(); rename.begin({ id, title }); }}>
      Rename session
    </OptionsMenuItem>}
    {recap && <OptionsMenuSwitch label="Recap" checked={recap.enabled} aria-disabled={recap.busy}
      onClick={event => { if (recap.busy) event.preventDefault(); }}
      onChange={event => { if (!recap.busy) void recap.change(event.currentTarget.checked); }} />}
    {messenger}
    {filters}
    {about && <OptionsMenuItem onClick={() => { close(); setAboutOpen(true); }}>About sandbox</OptionsMenuItem>}
    {deleteAction?.(close)}
  </>;
  return <>
    <div className="header-title-line">
      {editing && rename && <InlineTitleEditor controller={rename} />}
      {canRename || recap || messenger || filters || about || deleteAction ? <OptionsPopover menu label="Session options" align={editing ? "end" : "start"}
        className="session-title-options" panelClassName="session-title-menu" wrapTrigger={editing ? undefined : heading} triggerRef={button}
        trigger={{ className: editing ? "session-title-trigger session-title-edit-trigger" : "session-title-trigger",
          variant: "link", "aria-label": editing ? "Session options" : undefined, "data-filtered": filtersActive, children: <>{!editing && text}
          <ChevronDownIcon aria-hidden="true" size={16} />
        </> }}>
        {renderItems}
      </OptionsPopover> : !editing && heading(text)}
    </div>
    {recap?.error && <small className="rename-error" role="alert">{recap.error}</small>}
    {aboutOpen && about?.(() => setAboutOpen(false))}
  </>;
}
