import type { Session } from "./api";
import { opensFeed, startFeedOpen } from "./features/conversationHistory/feedOpenTiming";
import type { WorkspaceRoute } from "./workspaceNavigation";

/** App's navigation to a sandbox; false when the router refused it. */
type OpenSandbox = (item: Session) => boolean;

/**
 * A sidebar click. Its time is taken before navigation and measured as a
 * feed opening only once the router accepted it.
 */
export function openFromSidebar(open: OpenSandbox, item: Session, opened: WorkspaceRoute) {
  const start = performance.now();
  if (!open(item)) return false;
  if (opensFeed(item, opened)) startFeedOpen(item.id, start);
  return true;
}

/**
 * Open sandbox in Resources. It is not a measured feed opening. The button
 * leaves with Settings, so focus moves to the opened main area, and only
 * once the router accepted the navigation.
 */
export function openFromResources(open: OpenSandbox, item: Session, focusMain: () => void) {
  if (!open(item)) return false;
  focusMain();
  return true;
}
