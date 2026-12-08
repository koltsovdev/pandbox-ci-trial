import { useId, type ReactNode } from "react";

export function AgentOutputSection({ children }: { children: ReactNode }) {
  const headingID = useId();
  return (
    <section className="integration-agent-output" aria-labelledby={headingID}>
      <h3 id={headingID} className="form-field-label">Agent output</h3>
      <small>Changes save automatically.</small>
      {children}
    </section>
  );
}
