import { useEffect, useId, useLayoutEffect, useRef, useState, type ComponentProps, type KeyboardEvent, type ReactNode, type RefObject } from "react";
import { Button } from "./Button";
import { CheckboxMark } from "./Checkbox";
import { Switch } from "./Switch";
import "./OptionsPopover.css";

const menuItemClass = "ui-options-item";
const menuCheckboxProps = { role: "menuitemcheckbox", tabIndex: -1 } as const;

export function OptionsMenuItem({ variant = "link", ...props }: ComponentProps<typeof Button>) {
  return <Button {...props} className={menuItemClass} role="menuitem" tabIndex={-1} variant={variant} />;
}

export function OptionsMenuCheckbox({ label, checked, disabled, onChange }: {
  label: ReactNode;
  checked: boolean;
  disabled?: boolean;
  onChange: (checked: boolean) => void;
}) {
  return <Button {...menuCheckboxProps} aria-checked={checked} disabled={disabled}
    className={`${menuItemClass} ui-options-checkbox`} variant="link" onClick={() => onChange(!checked)}>
    <CheckboxMark checked={checked} />
    <span>{label}</span>
  </Button>;
}

export function OptionsMenuRadio({ label, checked, disabled, busy, onSelect }: {
  label: ReactNode;
  checked: boolean;
  disabled?: boolean;
  busy?: boolean;
  onSelect: () => void;
}) {
  return <Button role="menuitemradio" tabIndex={-1} aria-checked={checked} disabled={disabled} aria-disabled={busy || undefined}
    className={`${menuItemClass} ui-options-radio`} variant="link" onClick={() => { if (!busy && !checked) onSelect(); }}>
    <span className="ui-options-radio-mark" aria-hidden="true" data-checked={checked || undefined} />
    <span>{label}</span>
  </Button>;
}

export function OptionsMenuSwitch({ label, ...props }: ComponentProps<typeof Switch> & { label: string }) {
  return <label className={menuItemClass}><span>{label}</span>
    <Switch {...props} {...menuCheckboxProps} aria-label={label} />
  </label>;
}

function useMenuNavigation({ active, open, panel, button, setOpen, close }: {
  active?: boolean;
  open: boolean;
  panel: RefObject<HTMLDivElement | null>;
  button: RefObject<HTMLButtonElement | null>;
  setOpen: (open: boolean) => void;
  close: () => void;
}) {
  const startAtEnd = useRef(false);
  const options = () => Array.from(panel.current?.querySelectorAll<HTMLElement>(
    ":is([role='menuitem'], [role='menuitemcheckbox'], [role='menuitemradio']):not(:disabled)"
  ) ?? []);

  useLayoutEffect(() => {
    if (active && open) options().at(startAtEnd.current ? -1 : 0)?.focus();
  }, [active, open]);

  function onMenuKeyDown(event: KeyboardEvent) {
    if (!active) return;
    const { key, target } = event;
    if (open && key === "Tab" && event.shiftKey && target !== button.current) {
      event.preventDefault();
      close();
      return;
    }
    if (key === "Enter" && target instanceof HTMLInputElement && target.getAttribute("role") === menuCheckboxProps.role) {
      event.preventDefault();
      target.click();
      return;
    }
    if (!["ArrowDown", "ArrowUp", "Home", "End"].includes(key)) return;
    if (!open && target !== button.current) return;
    event.preventDefault();
    if (!open) {
      startAtEnd.current = key === "ArrowUp" || key === "End";
      setOpen(true);
      return;
    }
    const items = options();
    const index = items.indexOf(document.activeElement as HTMLElement);
    const next = key === "Home" ? 0 : key === "End" ? items.length - 1
      : key === "ArrowUp" ? (index <= 0 ? items.length - 1 : index - 1)
      : (index + 1) % items.length;
    items[next]?.focus();
  }

  return { onMenuKeyDown, startAtFirst: () => { startAtEnd.current = false; } };
}

export function OptionsPopover({ label, className, panelClassName, trigger, children, align = "end", menu, wrapTrigger, triggerRef }: {
  label: string;
  className?: string;
  panelClassName?: string;
  trigger: ComponentProps<typeof Button> & Record<`data-${string}`, string | boolean | undefined>;
  children: ReactNode | ((close: () => void) => ReactNode);
  align?: "start" | "end";
  menu?: boolean;
  wrapTrigger?: (button: ReactNode) => ReactNode;
  triggerRef?: RefObject<HTMLButtonElement | null>;
}) {
  const [open, setOpen] = useState(false);
  const id = useId();
  const container = useRef<HTMLDivElement>(null);
  const ownButton = useRef<HTMLButtonElement>(null);
  const button = triggerRef ?? ownButton;
  const panel = useRef<HTMLDivElement>(null);
  const close = () => {
    setOpen(false);
    button.current?.focus();
  };
  const { onMenuKeyDown, startAtFirst } = useMenuNavigation({ active: menu, open, panel, button, setOpen, close });

  useEffect(() => {
    if (!open) return;
    const closeOutside = (event: PointerEvent) => {
      if (event.target instanceof Node && !container.current?.contains(event.target)) setOpen(false);
    };
    document.addEventListener("pointerdown", closeOutside);
    return () => document.removeEventListener("pointerdown", closeOutside);
  }, [open]);

  const toggle = <Button {...trigger} ref={button} aria-expanded={open} aria-controls={id}
    aria-haspopup={menu ? "menu" : undefined} onClick={() => {
      startAtFirst();
      setOpen(value => !value);
    }} />;

  return <div className={["ui-options-popover", className].filter(Boolean).join(" ")} ref={container}
    onBlur={event => {
      if (event.relatedTarget && !event.currentTarget.contains(event.relatedTarget)) setOpen(false);
    }}
    onKeyDown={event => {
      if (event.key === "Escape" && open) {
        event.stopPropagation();
        event.preventDefault();
        close();
        return;
      }
      onMenuKeyDown(event);
    }}>
    {wrapTrigger ? wrapTrigger(toggle) : toggle}
    <div className={["ui-options-panel", panelClassName].filter(Boolean).join(" ")} id={id}
      ref={panel} data-align={align} role={menu ? "menu" : "group"} aria-label={label} hidden={!open}>
      {typeof children === "function" ? children(close) : children}
    </div>
  </div>;
}
