import type { HTMLAttributes } from "react";

type Props = Omit<HTMLAttributes<HTMLDivElement>, "onClick"> & {
  disabled?: boolean;
  onClick: () => void;
};

/** A control whose label and supporting text can be selected like a paragraph. */
export function SelectableButton({ disabled, onClick, ...props }: Props) {
  return <div {...props} role="button" tabIndex={disabled ? -1 : 0} aria-disabled={disabled || undefined}
    onClick={() => { if (!disabled) onClick(); }}
    onKeyDown={event => {
      if (event.key !== "Enter" && event.key !== " ") return;
      event.preventDefault();
      if (!disabled && !event.repeat && event.key === "Enter") onClick();
    }}
    onKeyUp={event => { if (!disabled && event.key === " ") onClick(); }} />;
}
