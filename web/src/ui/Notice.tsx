import type { ReactNode } from "react";
import "./Notice.css";

export function Notice({ children, action }: { children: ReactNode; action?: ReactNode }) {
  return <div className="ui-notice">
    <p role="status">{children}</p>
    {action}
  </div>;
}
