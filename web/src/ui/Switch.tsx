import type { ComponentPropsWithRef } from "react";
import "./Switch.css";

type SwitchProps = Omit<ComponentPropsWithRef<"input">, "type" | "role"> & {
  role?: "switch" | "menuitemcheckbox";
};

export function Switch({ className, role = "switch", ...props }: SwitchProps) {
  return <input {...props} className={["account-switch", className].filter(Boolean).join(" ")} type="checkbox" role={role} />;
}
