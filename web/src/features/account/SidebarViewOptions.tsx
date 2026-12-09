import { ChevronDownIcon } from "../../WorkspaceIcons";
import { OptionsPopover } from "../../ui/OptionsPopover";
import { RadioChoices } from "../../ui/RadioChoices";
import { Switch } from "../../ui/Switch";
import { useOwnerView } from "./OwnerViewProvider";

const sortOptions = [
  { value: "activity", label: "Last activity" },
  { value: "name", label: "Name" },
] as const;
const showOptions = [
  { value: "all", label: "All" },
  { value: "pairs", label: "Pairs" },
  { value: "solo", label: "Solo" },
] as const;

export function SidebarViewOptions({ settings }: { settings: ReturnType<typeof useOwnerView> }) {
  const { view, available, error, save } = settings;
  return <OptionsPopover label="Session view" className="sidebar-view-options" panelClassName="sidebar-view-panel"
    align="start" trigger={{ variant: "secondary", className: "sidebar-view-trigger", children: <>
      Sessions <ChevronDownIcon aria-hidden="true" />
    </> }}>
    <label className="sidebar-repository-option">
      Group by repository
      <Switch checked={view.group_by_repository} disabled={!available}
        onChange={event => save({ group_by_repository: event.currentTarget.checked })} />
    </label>
    <RadioChoices label="Sort by" value={view.session_sort} options={sortOptions} disabled={!available}
      onChange={session_sort => save({ session_sort })} />
    <RadioChoices label="Show" value={view.session_show} options={showOptions} disabled={!available}
      onChange={session_show => save({ session_show })} />
    {error ? <p className="sidebar-view-message" role="alert">{error}</p>
      : !available ? <p className="sidebar-view-message" role="status">Loading view settings…</p> : null}
  </OptionsPopover>;
}
