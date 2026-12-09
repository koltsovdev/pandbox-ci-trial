import type { ComponentPropsWithoutRef } from "react";
import "./DialogActions.css";

type DialogActionsProps = ComponentPropsWithoutRef<"div"> & { align?: "start" | "end" };

export function DialogActions({ align = "end", className, ...props }: DialogActionsProps) {
  return <div {...props} data-align={align} className={["auth-dialog-actions", className].filter(Boolean).join(" ")} />;
}
