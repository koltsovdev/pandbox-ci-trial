import type { ComponentPropsWithoutRef } from "react";
import "./SettingsGroup.css";

export function SettingsGroup({ className, ...props }: ComponentPropsWithoutRef<"div">) {
  return <div {...props} className={["account-group", className].filter(Boolean).join(" ")} />;
}
