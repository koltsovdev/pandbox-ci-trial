import { Combobox, useCombobox } from "@mantine/core";
import { Fragment, useEffect, useId, useMemo, useRef, useState, type CSSProperties, type ReactNode, type Ref } from "react";
import { technicalText } from "./Input";
import { ListboxOption } from "./ListboxOption";
import "./Input.css";
import "./Select.css";

export type SelectOption = {
  value: string;
  title: ReactNode;
  symbol?: ReactNode;
  description?: ReactNode;
  meta?: ReactNode;
  disabled?: boolean;
};

type SelectGroup = { label?: string; options: SelectOption[]; visibleCount?: number };
type MenuGroup = SelectGroup & { more?: { value: string; first?: string } };

type SelectProps = {
  id?: string;
  label: string;
  describedBy?: string;
  searchLabel?: string;
  optionsLabel?: string;
  value: string | null;
  display: ReactNode;
  getOptions: (query: string) => {
    groups: SelectGroup[];
    message?: ReactNode;
  };
  onChange: (value: string) => void;
  onSearchChange?: (query: string) => void;
  disabled?: boolean;
  loading?: boolean;
  /** A button below the options. */
  footerAction?: { label: string; onAction: () => void };
  /** A button beside each option of an ungrouped list. */
  optionAction?: { label: string; name: (option: SelectOption) => string; onAction: (value: string) => void };
  className?: string;
  triggerRef?: Ref<HTMLButtonElement>;
  dropdownWidth?: string;
  fitViewport?: boolean;
};

export function Select({
  id, label, describedBy, searchLabel, optionsLabel = label, value, display, getOptions, onChange, onSearchChange,
  disabled, loading, footerAction, optionAction, className, triggerRef, dropdownWidth = "target", fitViewport = false,
}: SelectProps) {
  const listID = useId();
  const valueID = useId();
  const currentOptionDescriptionID = useId();
  const optionsRef = useRef<HTMLDivElement>(null);
  const [query, setQuery] = useState("");
  const [activeOptionID, setActiveOptionID] = useState<string | null>(null);
  const [expandedGroups, setExpandedGroups] = useState<string[]>([]);
  const revealedOption = useRef<string | undefined>(undefined);
  function changeQuery(next: string) {
    setQuery(next);
    onSearchChange?.(next);
  }
  const store = useCombobox({
    loop: false,
    onDropdownOpen: () => {
      if (searchLabel) store.focusSearchInput();
    },
    onDropdownClose: source => {
      store.resetSelectedOption();
      setActiveOptionID(null);
      changeQuery("");
      if (source === "keyboard") store.focusTarget();
    },
  });
  const { dropdownOpened, selectActiveOption, selectFirstOption, selectOption } = store;
  const { groups, message, optionOrder } = useMemo(() => {
    const result = dropdownOpened ? getOptions(query) : { groups: [], message: undefined };
    const groups = result.groups.map((group, index): MenuGroup => {
      const { label, options, visibleCount } = group;
      if (!label || visibleCount === undefined || options.length <= visibleCount || expandedGroups.includes(label)) return group;
      return { ...group, options: options.slice(0, visibleCount), more: {
        value: `${listID}-more-${index}`, first: options.slice(visibleCount).find(option => !option.disabled)?.value,
      } };
    });
    const order = groups.map(({ label, options, more }) => ({
      label,
      options: options.map(({ value, disabled }) => ({ value, disabled: Boolean(disabled) })), more: more?.value,
    }));
    return { ...result, groups, optionOrder: JSON.stringify(order) };
  }, [dropdownOpened, expandedGroups, getOptions, listID, query]);
  useEffect(() => {
    if (!dropdownOpened) return;
    const revealed = revealedOption.current;
    revealedOption.current = undefined;
    const options = revealed ? [...(optionsRef.current?.querySelectorAll<HTMLElement>("[data-combobox-option]") ?? [])] : [];
    const index = options.findIndex(option => option.dataset.selectValue === revealed);
    if (index >= 0) {
      selectOption(index);
      setActiveOptionID(options[index].id);
    } else setActiveOptionID(query ? selectFirstOption() : selectActiveOption());
  }, [dropdownOpened, optionOrder, query, selectActiveOption, selectFirstOption, selectOption, value]);
  useEffect(() => {
    const list = optionsRef.current;
    if (!fitViewport || !dropdownOpened || !list || !activeOptionID) return;
    // Keep the keyboard target visible when the options area shrinks.
    const observer = new ResizeObserver(() => {
      const option = list.ownerDocument.getElementById(activeOptionID);
      if (!option || !list.contains(option)) return;
      const windowBox = list.getBoundingClientRect();
      const row = option.getBoundingClientRect();
      const top = row.top - windowBox.top;
      if (top < 0 || row.height > windowBox.height) list.scrollTop += top;
      else if (row.bottom > windowBox.bottom) list.scrollTop += row.bottom - windowBox.bottom;
    });
    observer.observe(list);
    return () => observer.disconnect();
  }, [fitViewport, dropdownOpened, activeOptionID]);

  // Mantine owns the highlight and navigation. Announce the ID from its store
  // for programmatic selection as well as arrow keys.
  function announce(select: () => string | null) {
    return () => {
      const id = select();
      setActiveOptionID(id);
      return id;
    };
  }
  const searchableStore = {
    ...store,
    selectActiveOption: announce(selectActiveOption),
    selectNextOption: announce(store.selectNextOption),
    selectPreviousOption: announce(store.selectPreviousOption),
  };
  const renderOption = (option: SelectOption) => (
    <Combobox.Option key={option.value} value={option.value} active={option.value === value}
      aria-selected={option.value === value} disabled={option.disabled} aria-disabled={option.disabled}
      aria-describedby={option.value === value ? currentOptionDescriptionID : undefined}
      className="ui-select-option" data-select-value={option.value}>
      <ListboxOption as="span" title={option.title} symbol={option.symbol}
        description={option.description} meta={option.meta} />
    </Combobox.Option>
  );

  const list = <Combobox.Options ref={optionsRef} id={listID} className="ui-select-options" aria-label={optionsLabel} aria-busy={loading}
    data-expandable-groups={groups.some(group => group.visibleCount !== undefined) || undefined}>
    {groups.map(({ label: title, options, more, visibleCount }, index) => title
      ? <Combobox.Group key={title} label={title} classNames={visibleCount === undefined ? undefined : {groupLabel: "ui-select-group-divider"}}>
        {options.map(renderOption)}
        {more && <Combobox.Option value={more.value} className="ui-select-option ui-select-more" aria-label={`More ${title} options`}>
          <ListboxOption as="span" title="More" />
        </Combobox.Option>}
      </Combobox.Group>
      : <Fragment key={index}>{options.map(renderOption)}</Fragment>)}
  </Combobox.Options>;
  const actionOptions = optionAction ? groups.flatMap(group => group.options) : [];

  return (
    <div className={["ui-select", className].filter(Boolean).join(" ")}
      onBlur={event => { if (!event.currentTarget.contains(event.relatedTarget)) store.closeDropdown(); }}
      // The popover closes the list on the way down, so on the way up the key
      // would look unused and close the dialog around the list as well.
      onKeyDownCapture={event => {
        if (event.key !== "Escape" || !dropdownOpened || event.nativeEvent.isComposing) return;
        event.stopPropagation();
        store.closeDropdown("keyboard");
      }}>
      <span id={currentOptionDescriptionID} hidden>Current selection</span>
      {/* A list kept in the page while closed is placed while hidden, so opening it scrolled the page to a wrong place. */}
      <Combobox store={searchableStore} keepMounted={false} withinPortal={false} position="bottom-start" width={dropdownWidth}
        offset={5.6} middlewares={{ flip: fitViewport, shift: fitViewport, size: fitViewport }} preventPositionChangeWhenVisible={!fitViewport}
        transitionProps={{ duration: 0 }}
        onOptionSubmit={next => {
          const expansion = groups.find(group => group.more?.value === next);
          const label = expansion?.label;
          if (label) {
            revealedOption.current = expansion.more?.first;
            setExpandedGroups(current => [...current, label]);
            return;
          }
          onChange(next);
          store.closeDropdown();
          store.focusTarget();
        }}>
        <Combobox.Target targetType="button" withAriaAttributes={false}>
          <button id={id} ref={triggerRef} className="form-field-control ui-select-trigger" type="button"
            aria-label={label} aria-describedby={describedBy ? `${valueID} ${describedBy}` : valueID}
            role={searchLabel ? undefined : "combobox"}
            aria-activedescendant={!searchLabel && dropdownOpened ? activeOptionID ?? undefined : undefined}
            aria-expanded={store.dropdownOpened}
            aria-haspopup="listbox" aria-controls={store.dropdownOpened ? listID : undefined}
            disabled={disabled} onClick={() => store.toggleDropdown("mouse")}>
            <span className="ui-select-value" id={valueID}>{display}</span>
            <span className="ui-select-chevron" aria-hidden="true" />
          </button>
        </Combobox.Target>
        <Combobox.Dropdown className="ui-select-dropdown" data-fit-viewport={fitViewport || undefined}>
          {searchLabel && <Combobox.Search {...technicalText} value={query} onChange={event => changeQuery(event.currentTarget.value)}
            aria-label={searchLabel} placeholder={searchLabel} role="combobox" type="search"
            aria-autocomplete="list" aria-expanded={dropdownOpened}
            aria-controls={dropdownOpened ? listID : undefined}
            aria-activedescendant={dropdownOpened ? activeOptionID ?? undefined : undefined}
            classNames={{ wrapper: "ui-select-search-wrapper", input: "form-field-control ui-select-search" }}
            rightSectionWidth="2rem" rightSectionPointerEvents="auto"
            rightSectionProps={{ className: "ui-select-search-actions" }}
            rightSection={query && <Combobox.ClearButton type="button" tabIndex={0}
              aria-hidden={false} aria-label="Clear search" size="xs" className="ui-select-clear"
              style={{ background: "transparent" }} onClear={() => {
                store.searchRef.current?.focus();
                changeQuery("");
              }} />} />}
          {/* An option cannot hold a button, so the actions follow the listbox and share its rows. */}
          {optionAction ? <div className="ui-select-rows" style={{ "--ui-select-row-count": Math.max(1, actionOptions.length) } as CSSProperties}>
            {list}
            <div className="ui-select-actions" onMouseDown={event => event.preventDefault()}>
              {actionOptions.map(option => <button key={option.value} type="button" aria-label={optionAction.name(option)}
                onClick={() => { store.closeDropdown(); optionAction.onAction(option.value); }}>{optionAction.label}</button>)}
            </div>
          </div> : list}
          {message && <p className="ui-select-message" role="status">{message}</p>}
          {footerAction && <div className="ui-select-footer" onMouseDown={event => event.preventDefault()}>
            <button type="button" onClick={() => { store.closeDropdown(); footerAction.onAction(); }}>{footerAction.label}</button>
          </div>}
        </Combobox.Dropdown>
      </Combobox>
    </div>
  );
}
