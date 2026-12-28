import type { ComponentPropsWithRef } from "react";
import "./Button.css";

type ButtonProps = ComponentPropsWithRef<"button"> & {
  variant?: "primary" | "secondary" | "cancel" | "danger" | "danger-link" | "link" | "inset-link" | "dashed";
  touchTarget?: boolean;
} & (
  | { appearance?: "regular" | "compact" | "dialog" | "list" | "editor" }
  | { appearance: "icon"; "aria-label": string }
);

export function Button({ appearance = "regular", variant = "primary", type = "button", className, touchTarget, ...props }: ButtonProps) {
  const classes = appearance === "compact" ? ["account-button", variant === "danger" && "account-danger"]
    : appearance === "dialog" ? [`auth-dialog-${variant}`] : [];
  return (
    <button {...props} type={type} data-appearance={appearance} data-variant={variant} data-touch-target={touchTarget || undefined}
      className={["ui-button", ...classes, className].filter(Boolean).join(" ")} />
  );
}

export function ButtonLink({ className, ...props }: ComponentPropsWithRef<"a">) {
  return <a {...props} data-variant="primary"
    className={["ui-button", className].filter(Boolean).join(" ")} />;
}
