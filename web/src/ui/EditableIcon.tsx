import { IconPencil } from "@tabler/icons-react";
import type { ReactNode } from "react";
import "./EditableIcon.css";

type Props = {
  label: string;
  children: ReactNode;
  disabled?: boolean;
  onClick: () => void;
};

export function EditableIcon({ label, children, disabled, onClick }: Props) {
  return (
    <button type="button" className="ui-editable-icon" aria-label={label} aria-haspopup="dialog" disabled={disabled} onClick={onClick}>
      {children}
      <span className="ui-editable-icon-pencil" aria-hidden="true"><IconPencil size={12} /></span>
    </button>
  );
}
