import { IconCheck, IconChevronDown, IconDots } from "@tabler/icons-react";
import { createContext, useContext, useEffect, useLayoutEffect, useRef, useState, type KeyboardEvent, type MouseEvent } from "react";
import { OptionsMenuItem } from "../../ui/OptionsPopover";
import { maxSessionGroups, maxSessionGroupNameChars, type SessionGroups } from "../sessionGroups";
import type { RowTarget } from "./focusSessionRow";

export type Menu = { target: RowTarget; anchor: HTMLElement; label: string };
export const GroupMenuContext = createContext<((menu: Menu) => void) | undefined>(undefined);

export function MenuButton({ label, target }: { label: string; target: RowTarget }) {
  const open = useContext(GroupMenuContext);
  if (!open) return null;
  return <button type="button" data-list-menu aria-label={label} aria-haspopup="menu"
    onClick={event => open({ target, label, anchor: event.currentTarget })}><IconDots aria-hidden="true" /></button>;
}

export function openRowMenu(event: MouseEvent | KeyboardEvent) {
  if (!(event.target instanceof Element)) return;
  const row = event.target.closest(".session-row, .sandbox-heading, .sidebar-project-title");
  const trigger = row?.querySelector<HTMLButtonElement>("[data-list-menu]");
  if (!trigger) return;
  event.preventDefault();
  trigger.click();
}

export function GroupMenu({ menu: { target, anchor, label }, settings, close, edit }: {
  menu: Menu; settings: SessionGroups; close: (focus?: RowTarget) => void; edit: (target: RowTarget) => void;
}) {
  const ref = useRef<HTMLDivElement>(null);
  const { groups, moveGroup, remove, moveSession } = settings;
  const { sessionID, groupID } = target;
  const index = groups.findIndex(g => g.id === groupID);
  const current = groups.find(g => sessionID && g.session_ids.includes(sessionID));
  const items = () => Array.from(ref.current!.querySelectorAll<HTMLButtonElement>("button:not(:disabled)"));

  useLayoutEffect(() => {
    const panel = ref.current!;
    anchor.setAttribute("aria-expanded", "true");
    const rect = anchor.getBoundingClientRect();
    const nav = anchor.closest("nav")!.getBoundingClientRect();
    panel.style.left = Math.max(nav.left, nav.right - panel.offsetWidth) + "px";
    panel.style.top = Math.max(nav.top, Math.min(rect.bottom, nav.bottom - panel.offsetHeight)) + "px";
    items()[0]?.focus({ preventScroll: true });
    return () => anchor.removeAttribute("aria-expanded");
  }, [anchor]);

  useEffect(() => {
    const outside = (event: PointerEvent) => {
      if (event.target instanceof Node && !ref.current?.contains(event.target)) close();
    };
    document.addEventListener("pointerdown", outside);
    return () => document.removeEventListener("pointerdown", outside);
  }, [close]);

  function keyDown(event: KeyboardEvent) {
    event.stopPropagation();
    const key = event.key;
    if (key === "Escape") {
      event.preventDefault();
      close(target);
    } else if (["ArrowUp", "ArrowDown", "Home", "End"].includes(key)) {
      event.preventDefault();
      const buttons = items();
      const i = buttons.indexOf(document.activeElement as HTMLButtonElement);
      const next = key === "Home" ? 0 : key === "End" ? -1 : key === "ArrowUp" ? i - 1 : (i + 1) % buttons.length;
      buttons.at(next)?.focus();
    }
  }

  const move = (id: string | null) => { close(target); moveSession(sessionID!, id); };
  return <div ref={ref} className="ui-options-panel session-list-menu" data-list-menu role="menu" aria-label={label}
    onKeyDown={keyDown} onBlur={event => { if (event.relatedTarget && !event.currentTarget.contains(event.relatedTarget)) close(); }}>
    {sessionID && <>
      {groups.length > 0 && <div className="ui-options-section-heading">{label}</div>}
      {groups.map(group => <OptionsMenuItem key={group.id} aria-current={current === group || undefined}
        onClick={() => current === group ? close(target) : move(group.id)}>{group.name}{current === group && <IconCheck aria-label="Current group" />}</OptionsMenuItem>)}
      {groups.length > 0 && <div role="separator" />}
      <OptionsMenuItem disabled={groups.length >= maxSessionGroups} onClick={() => edit(target)}>New group…</OptionsMenuItem>
      {current && <OptionsMenuItem onClick={() => move(null)}>Remove from group</OptionsMenuItem>}
    </>}
    {groupID && index >= 0 && <>
      <OptionsMenuItem onClick={() => edit(target)}>Rename</OptionsMenuItem>
      {index > 0 && <OptionsMenuItem onClick={() => { close(target); moveGroup(groupID, groups[index - 1].id); }}>Move up</OptionsMenuItem>}
      {index + 1 < groups.length && <OptionsMenuItem onClick={() => { close(target); moveGroup(groupID, groups[index + 2]?.id ?? null); }}>Move down</OptionsMenuItem>}
      <div role="separator" />
      <OptionsMenuItem onClick={() => {
        close({ groupID: (groups[index + 1] ?? groups[index - 1])?.id });
        remove(groupID);
      }}>Delete group</OptionsMenuItem>
    </>}
  </div>;
}

export function newGroupName(groups: SessionGroups["groups"]) {
  const names = new Set(groups.map(g => g.name));
  let name = "New group";
  for (let n = 2; names.has(name); n++) name = "New group " + n;
  return name;
}

export function GroupName({ initial, rename, onFinish }: { initial: string; rename?: boolean; onFinish: (name?: string, blur?: boolean) => void }) {
  const inputRef = useRef<HTMLInputElement>(null);
  useLayoutEffect(() => {
    const field = inputRef.current!;
    field.focus({ preventScroll: true });
    field.scrollIntoView({ block: "nearest" });
  }, []);
  const initialName = useRef(initial);
  const [input, setInput] = useState(initial);
  const name = input.trim();
  const tooLong = [...name].length > maxSessionGroupNameChars;
  const changed = rename && name === initialName.current ? undefined : name;
  return <div className="session-group-name" data-list-menu>
    <IconChevronDown aria-hidden="true" />
    <input ref={inputRef} aria-label="Group name" value={input} onFocus={event => event.target.select()}
      onChange={event => setInput(event.target.value)} onBlur={() => onFinish(tooLong ? undefined : changed, true)}
      onKeyDown={event => {
        event.stopPropagation();
        if (event.nativeEvent.isComposing) return;
        if (event.key === "Escape" || event.key === "Enter") {
          event.preventDefault();
          if (event.key === "Escape") onFinish();
          else if (!tooLong) onFinish(changed);
        }
      }} />
    {tooLong && <small role="alert">Use up to {maxSessionGroupNameChars} characters.</small>}
  </div>;
}
