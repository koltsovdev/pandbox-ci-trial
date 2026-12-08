import type { ComponentPropsWithRef, ReactNode } from "react";
import "./ListboxOption.css";

type OptionContent = {
  symbol?: ReactNode;
  title: ReactNode;
  description?: ReactNode;
  meta?: ReactNode;
};
type ListboxOptionProps = OptionContent & { className?: string; active?: boolean } & (
  | ({ as?: "button" } & Omit<ComponentPropsWithRef<"button">, "children" | "title" | "type" | "role">)
  | { as: "span" }
);

export function ListboxOption({ as, symbol, title, description, meta, active, className, ...props }: ListboxOptionProps) {
  const classes = ["ui-listbox-option", className].filter(Boolean).join(" ");
  const content = <>
    {symbol !== undefined && <span className="ui-listbox-option-symbol" aria-hidden="true">{symbol}</span>}
    <span className="ui-listbox-option-copy"><strong>{title}</strong>{description !== undefined && <small>{description}</small>}</span>
    {meta !== undefined && <span className="ui-listbox-option-meta">{meta}</span>}
  </>;
  if (as === "span") return <span className={classes}>{content}</span>;
  return <button {...props} type="button" role="option" data-active={active || undefined} className={classes}>{content}</button>;
}
