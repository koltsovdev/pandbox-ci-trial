import type { Session, TerminalResource } from "../../api";
import type { WorkspaceCoordinator } from "../../workspaceStream";
import { SandboxResources } from "./SandboxResources";
import type { SandboxNavigation } from "./SandboxUsageTable";
import { StatisticsPanel } from "./StatisticsPanel";

/** The Resources tab of Settings. Its summary and Docker usage load together, on first use. */
export function ResourcesTab(props: { navigation: SandboxNavigation; sessions: Session[]; tabs: Record<string, TerminalResource[]>; workspace?: WorkspaceCoordinator }) {
  return <>
    <SandboxResources />
    <StatisticsPanel {...props} />
  </>;
}
