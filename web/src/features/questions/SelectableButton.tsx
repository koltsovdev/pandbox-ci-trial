import { createContext, useContext, type HTMLAttributes } from "react";

// Native fieldsets do not disable elements with a button role.
export const DisableSelectableButtons = createContext(false);

type Props = Omit<HTMLAttributes<HTMLDivElement>, "onClick"> & {
  disabled?: boolean;
  onClick: () => void;
};

/** A control whose label and supporting text can be selected like a paragraph. */
export function SelectableButton({ disabled, onClick, ...props }: Props) {
  const inactive = useContext(DisableSelectableButtons) || disabled;
  return <div {...props} role="button" tabIndex={inactive ? -1 : 0} aria-disabled={inactive || undefined}
    onClick={() => { if (!inactive) onClick(); }}
    onKeyDown={event => {
      if (event.key !== "Enter" && event.key !== " ") return;
      event.preventDefault();
      if (!inactive && !event.repeat && event.key === "Enter") onClick();
    }}
    onKeyUp={event => { if (!inactive && event.key === " ") onClick(); }} />;
}
