import type { ReactNode } from "react";
import "./DropOverlay.css";

export function DropOverlay({ label, icon }: { label: string; icon?: ReactNode }) {
  return <div className="ui-drop-overlay">
    {icon}
    <span>{label}</span>
  </div>;
}
