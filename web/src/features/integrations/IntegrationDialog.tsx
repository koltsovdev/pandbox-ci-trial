import type { ComponentProps } from "react";
import { Dialog } from "../../ui/Dialog";
import "./integration-controls.css";

type Props = Pick<ComponentProps<typeof Dialog>, "opened" | "onCancel" | "title" | "children" | "withCloseButton" | "size" | "busy" | "closeOnClickOutside"> & {
  className?: string;
  titleLabel?: string;
};

export function IntegrationDialog({ className = "", size = "36rem", titleLabel, withCloseButton = false, ...props }: Props) {
  return (
    <Dialog
      {...props}
      centered
      transitionProps={{ duration: 0 }}
      size={size}
      zIndex={180}
      xOffset="calc(1rem + 3px)"
      yOffset="1rem"
      withCloseButton={withCloseButton}
      closeButtonProps={{ "aria-label": "Close" }}
      attributes={titleLabel ? { title: { "aria-label": titleLabel } } : undefined}
      cancelOnEscape
      overlayProps={{ gradient: "var(--color-scrim)" }}
      classNames={{ content: `integration-dialog ${className}` }}
    />
  );
}
