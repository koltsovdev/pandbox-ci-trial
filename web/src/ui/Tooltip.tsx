import { Tooltip as MantineTooltip, type TooltipProps } from "@mantine/core";
import type { ComponentPropsWithRef, ReactNode } from "react";
import "./Tooltip.css";

type Props = Pick<TooltipProps, "children" | "label" | "opened" | "position" | "middlewares"> & {
  variant?: "action";
  shortcut?: readonly string[];
  description?: ReactNode;
  /** Whether a tap opens it. The browser ends the hover it emulates for a tap at once, so a tooltip that has to stay is opened by its owner. */
  touch?: boolean;
};

export function Tooltip({ position = "top", label, variant, shortcut, description, touch = variant !== "action", ...props }: Props) {
  const action = variant === "action";
  return (
    <MantineTooltip
      {...props}
      label={description || shortcut?.length ? <>{label}
        {description && <span className="ui-tooltip-description">{description}</span>}
        {shortcut?.length ? <span className="ui-tooltip-shortcut">
          {shortcut.map(key => <kbd key={key}>{key}</kbd>)}
        </span> : null}
      </> : label}
      classNames={{ tooltip: action ? "ui-tooltip ui-tooltip-action" : "ui-tooltip" }}
      position={position}
      withArrow={action}
      arrowPosition="center"
      arrowSize={action ? 8 : undefined}
      offset={action ? 4 : undefined}
      inline
      interactive={!action}
      multiline
      events={{ hover: true, focus: true, touch }}
    />
  );
}

// TooltipSurface lets a custom anchor position a readout using the shared theme.
export function TooltipSurface({ className, ...props }: ComponentPropsWithRef<"div">) {
  return <div {...props} className={["ui-tooltip", className].filter(Boolean).join(" ")} />;
}
