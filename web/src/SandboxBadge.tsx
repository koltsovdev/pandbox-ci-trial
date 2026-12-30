import type { CSSProperties } from "react";
import type { Session } from "./api";
import { useOwnerTheme } from "./features/account/OwnerThemeProvider";

/** The sandbox's name in its colour, as the sidebar shows it, or as text when the owner prefers. */
export function SandboxBadge({ sandbox, className = "" }: { sandbox: Pick<Session, "display_identity">; className?: string }) {
  const { sandboxNameStyle } = useOwnerTheme();
  const identity = sandbox.display_identity;
  if (sandboxNameStyle === "text") return <span className="sandbox-name-text">{identity?.name ?? "Sandbox"}</span>;
  if (!identity) return <strong className={`sandbox-badge ${className}`}>SANDBOX</strong>;
  const style = { "--sandbox-color": identity.background, "--sandbox-ink": identity.foreground } as CSSProperties;
  return <strong className={`sandbox-badge ${className}`} style={style}>{identity.name}</strong>;
}
