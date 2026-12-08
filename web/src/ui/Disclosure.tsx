import type { ComponentPropsWithoutRef, ComponentPropsWithRef, ReactNode } from "react";
import "./Button.css";
import "./Disclosure.css";

type DisclosureProps = ComponentPropsWithoutRef<"details"> & { summary: ReactNode };

export function Disclosure({ summary, children, className, ...props }: DisclosureProps) {
  return <details {...props} className={["ui-disclosure", className].filter(Boolean).join(" ")}>{summary}{children}</details>;
}

export function DisclosureIndicator({ children }: { children: ReactNode }) {
  return <span className="account-button account-disclosure">{children}</span>;
}

type DisclosureTriggerProps = Omit<ComponentPropsWithRef<"button">, "aria-controls" | "aria-expanded"> & {
  appearance?: "chevron" | "plain";
  expanded: boolean;
  controls: string;
};

export function DisclosureTrigger({ appearance = "chevron", expanded, controls, type = "button", className, ...props }: DisclosureTriggerProps) {
  return <button {...props} type={type} aria-expanded={expanded} aria-controls={controls}
    data-appearance={appearance}
    className={["ui-disclosure-trigger", className].filter(Boolean).join(" ")} />;
}
