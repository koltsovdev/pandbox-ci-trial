import type { SessionSection } from "./sections";

export type RowTarget = { sessionID?: string; terminalID?: string; groupID?: string };

export function focusSessionRow(nav: HTMLElement | null, target: RowTarget, sections: SessionSection[]) {
  if (!nav) return;
  const { sessionID, terminalID, groupID } = target;
  const buttons = Array.from(nav.querySelectorAll<HTMLButtonElement>("button[data-sandbox-id]"));
  const row = terminalID && buttons.find(button => button.dataset.terminalId === terminalID);
  const section = sections.find(s => sessionID ? s.sessions.some(session => session.id === sessionID) : groupID && s.groupID === groupID);
  const heading = Array.from(nav.querySelectorAll<HTMLButtonElement>("button[data-section-key]"))
    .find(button => button.dataset.sectionKey === section?.key);
  (row || buttons.find(button => button.dataset.sandboxId === sessionID) || heading ||
    nav.parentElement?.querySelector<HTMLButtonElement>("[data-new-group]"))?.focus();
}
