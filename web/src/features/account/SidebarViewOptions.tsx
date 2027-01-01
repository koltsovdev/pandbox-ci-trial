import { ChevronDownIcon } from "../../WorkspaceIcons";
import { OptionsPopover } from "../../ui/OptionsPopover";
import { RadioChoices } from "../../ui/RadioChoices";
import { Switch } from "../../ui/Switch";
import type { useOwnerView } from "./OwnerViewProvider";

const groupOptions = [
  { value: "repository", label: "Repository" },
  { value: "groups", label: "My groups" },
  { value: "none", label: "None" },
] as const;
const sortOptions = [
  { value: "activity", label: "Last activity" },
  { value: "created", label: "Created" },
  { value: "name", label: "Name" },
] as const;

export function SidebarViewOptions({ settings }: { settings: ReturnType<typeof useOwnerView> }) {
  const { view, extended, available, error, save } = settings;
  return <OptionsPopover label="Session view" className="sidebar-view-options" panelClassName="sidebar-view-panel"
    align="start" trigger={{ variant: "secondary", className: "sidebar-view-trigger",
      onClickCapture: event => {
        const button = event.currentTarget;
        button.parentElement?.style.setProperty("--view-top", button.getBoundingClientRect().bottom + 5 + "px");
      },
      children: <>
      Sessions <ChevronDownIcon aria-hidden="true" />
    </> }}>
    <RadioChoices label="Group by" value={view.session_group ?? (view.group_by_repository ? "repository" : "none")} options={groupOptions.filter(o => extended || o.value !== "groups")}
      disabled={!available} onChange={session_group => save({ session_group })} />
    <RadioChoices label="Sort by" value={view.session_order ?? view.session_sort} options={sortOptions.filter(o => extended || o.value !== "created")}
      disabled={!available} onChange={session_order => save({ session_order })} />
    {extended && <label className="sidebar-repository-option">
      Show automatic
      <Switch checked={view.show_automatic} disabled={!available}
        onChange={event => save({ show_automatic: event.currentTarget.checked })} />
    </label>}
    {error ? <p className="sidebar-view-message" role="alert">{error}</p>
      : !available ? <p className="sidebar-view-message" role="status">Loading view settings…</p> : null}
  </OptionsPopover>;
}
