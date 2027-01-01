import { createContext, Suspense, useContext, useState, type ReactNode } from "react";
import { lazySection } from "../../lazySection";
import { AGENTS, type AgentKind } from "../../agents";
import { selectionLabels, useAgentCatalog } from "../../agentCatalog";
import { api, type EnvironmentProfile, type Session } from "../../api";
import { SandboxBadge } from "../../SandboxBadge";
import { Button } from "../../ui/Button";
import { useDateTime } from "../../ui/DateTime";
import { Dialog } from "../../ui/Dialog";
import { Tooltip } from "../../ui/Tooltip";
import { useCopyText } from "../../ui/useCopyText";
import type { WorkspaceCoordinator } from "../../workspaceStream";
import { useProtectedRead } from "../auth/useProtectedRead";
import { subscribeProfiles } from "../new-sandbox/profileSource";
import type { Metric } from "../statistics/StatisticsChart";
import { gib, vcpu } from "../statistics/series";
import type { MetricCoverage } from "../statistics/types";
import type { StatisticsCursor } from "../statistics/useStatisticsCursor";
import { useStatistics } from "../statistics/useStatistics";
import { agentLineup, environmentComponents, environmentDifference, messengerLabel, relativeTime, sandboxSeries, sandboxStatus, uptime, type MessengerFields,
  type SandboxAgent, type Trace } from "./aboutSandboxModel";
import "../profiles/profiles.css";
import "../statistics/Statistics.css";
import "./AboutSandbox.css";

export type { SandboxAgent };

/** What the window may ask the app to do; without a provider those controls are hidden. */
export const AboutSandboxActions = createContext<{
  openProfile: (id: string) => void;
  newSandboxWithProfile: (id: string) => void;
} | null>(null);

const chats: Partial<Record<NonNullable<Session["session_integration"]>, string>> = { api: "API", telegram: "Telegram", mattermost: "Mattermost" };
const serviceStates: Record<string, [label: string, tone: string]> = {
  ready: ["Ready", "success"], ready_at_start: ["Ready", "success"], preparing: ["Preparing", "accent"],
  recovering: ["Recovering", "accent"], degraded: ["Degraded", "danger"], deleting: ["Deleting", "muted"],
};
const kinds = { tools: "Tools", services: "Services", browser: "Browser" } as const;

function useProfiles() {
  const [profiles, setProfiles] = useState<EnvironmentProfile[]>();
  useProtectedRead(() => subscribeProfiles(event => { if (event.type === "profiles") setProfiles(event.result.profiles); }), []);
  return profiles;
}

type SandboxRecord = { state: "loading" } | { state: "failed" } | { state: "loaded"; session: Session };

// The workspace stream leaves out the profile, the recorded environment and the
// checkout, so the window reads the sandbox's full record once each time it
// opens, and again on Retry.
function useSandboxRecord(id: string) {
  const [record, setRecord] = useState<SandboxRecord>({ state: "loading" });
  const [attempt, setAttempt] = useState(0);
  useProtectedRead(() => {
    const controller = new AbortController();
    setRecord({ state: "loading" });
    api.session(id, controller.signal).then(
      ({ session }) => { if (!controller.signal.aborted) setRecord(session.id === id ? { state: "loaded", session } : { state: "failed" }); },
      () => { if (!controller.signal.aborted) setRecord({ state: "failed" }); });
    return () => controller.abort();
  }, [id, attempt]);
  return { record, retry: () => setAttempt(value => value + 1) };
}

const Row = ({ label, children }: { label: string; children: ReactNode }) =>
  <div className="about-sandbox-row"><dt>{label}</dt><dd>{children}</dd></div>;
const Skeleton = ({ width }: { width: string }) => <span className="about-sandbox-skeleton" style={{ width }} />;
const Muted = ({ children }: { children: ReactNode }) => <span className="about-sandbox-muted">{children}</span>;

function When({ value, now }: { value: string; now: number }) {
  const { formatDateTime } = useDateTime();
  return <Tooltip label={formatDateTime(value)}><span className="about-sandbox-when">{relativeTime(value, now)}</span></Tooltip>;
}

type ChartView = typeof import("../statistics/StatisticsChart").StatisticsChart;
const ChartContext = createContext<ChartView | null | undefined>(undefined);
const WithCharts = lazySection<{ children: ReactNode }>("AboutSandboxCharts", async () => {
  const { StatisticsChart } = await import("../statistics/StatisticsChart");
  return ({ children }) => <ChartContext.Provider value={StatisticsChart}>{children}</ChartContext.Provider>;
}, ({ children }) => <ChartContext.Provider value={null}>{children}</ChartContext.Provider>);

// The Statistics page's chart for this sandbox alone, over its default hour.
function Chart({ metric, trace, period }: { metric: Metric; trace: Trace; period: [number, number] }) {
  const StatisticsChart = useContext(ChartContext);
  const [cursor, setCursor] = useState<StatisticsCursor | null>(null);
  return <div className="statistics-design about-sandbox-chart" aria-busy={StatisticsChart === undefined}>
    {StatisticsChart === null ? <Muted>Chart unavailable</Muted> : StatisticsChart &&
      <StatisticsChart metric={metric} variant="sandbox" window={period} range="1h" reading={trace.points.at(-1)?.reading ?? "—"}
        available={trace.points.length > 0} host={{ points: trace.points, step: trace.step }} overlay={{ points: [], step: trace.step }}
        capacity={trace.capacity} cursor={cursor} onCursorChange={setCursor} />}
  </div>;
}

const partial = (coverage?: MetricCoverage) => Boolean(coverage && coverage.known < coverage.expected);
const measured = (value: string, isPartial: boolean) => <>{value}{isPartial && <Muted> · partial measurement</Muted>}</>;

// One read-only window for every place the session title menu offers it,
// mounted only while open. It uses the session from the workspace stream, the
// sandbox's full record, the streamed profiles and statistics, and the
// conversation's participants and messenger position when known.
export function AboutSandbox({ onClose, sandbox, workspace, agents, messenger }: {
  onClose: () => void; sandbox: Session; workspace?: WorkspaceCoordinator; agents?: SandboxAgent[]; messenger?: MessengerFields;
}) {
  const actions = useContext(AboutSandboxActions);
  const profiles = useProfiles();
  const { record, retry } = useSandboxRecord(sandbox.id);
  const full = record.state === "loaded" ? record.session : undefined;
  const { catalog } = useAgentCatalog();
  const { timeZone } = useDateTime();
  const { latest, history } = useStatistics(workspace, "1h", sandbox.id);
  const [now] = useState(() => Date.now());
  const { copyTarget, copyStatus, copy } = useCopyText<HTMLElement>(sandbox.id);
  const status = sandboxStatus(sandbox);
  const preparing = status.label === "Preparing";
  const profile = profiles?.find(item => item.id === full?.profile_id);
  // New sandboxes get the profile's ready environment. The revision also counts
  // renames and pending or discarded changes, so it is not compared.
  const next = profile?.ready, built = full?.environment;
  const changes = next && built && next.environment_fingerprint !== built.environment_fingerprint ? environmentDifference(built, next) : undefined;
  const lineup = agentLineup(sandbox, agents);
  const chat = sandbox.session_integration && chats[sandbox.session_integration];
  const reading = latest?.sandboxes.find(item => item.id === sandbox.id);
  const compute = reading?.compute;
  const series = sandboxSeries(history);
  const period: [number, number] = history ? [Date.parse(history.from), Date.parse(history.to)] : [now - 3_600_000, now];
  const go = (action: () => void) => { action(); onClose(); };

  const environment = record.state === "loading"
    ? <dl className="about-sandbox-rows" aria-busy="true">
      <Row label="Profile"><Skeleton width="7.5rem" /></Row><Row label="Tools"><Skeleton width="17rem" /></Row>
      <Row label="Services"><Skeleton width="13rem" /></Row><Row label="Browser"><Skeleton width="9rem" /></Row>
    </dl>
    : !full ? <div className="about-sandbox-error" role="alert">
      <p>Couldn’t load the profile and components.</p>
      <Button appearance="compact" variant="secondary" onClick={retry}>Retry</Button>
    </div>
    : <dl className="about-sandbox-rows">
      {full.profile_id && <Row label="Profile">
        {!profiles ? <Skeleton width="7.5rem" /> : !profile ? <Muted>Deleted profile</Muted> : <>
          {actions ? <Button appearance="list" variant="link" className="about-sandbox-link"
            onClick={() => go(() => actions.openProfile(profile.id))}>{profile.name}</Button> : profile.name}
          {profile.id === "default" && <> <span className="profile-system-mark">System</span></>}
        </>}
      </Row>}
      {changes && profile && <div className="about-sandbox-notice" role="note">
        <p><strong>{profile.name} has changed since this sandbox was created.</strong> New sandboxes get the current version; this one keeps what it was built with.</p>
        {changes.length > 0 && <ul aria-label="What changed">{changes.map(change => <li key={change.text} data-change={change.kind}>{change.text}</li>)}</ul>}
        {actions && <Button appearance="compact" variant="secondary" onClick={() => go(() => actions.newSandboxWithProfile(profile.id))}>
          New sandbox with the current profile</Button>}
      </div>}
      {full.environment && (["tools", "services", "browser"] as const).map(kind => {
        const items = environmentComponents(full.environment!).filter(item => item.kind === kind);
        if (kind === "browser" && !items.length) return null;
        return <Row key={kind} label={kinds[kind]}>{items.length ? <span className="about-sandbox-chips">{items.map(item => {
          const service = kind === "services" ? full.services?.find(entry => `services:${entry.id}` === item.key) : undefined;
          const [state, tone] = service ? serviceStates[service.state] ?? [service.state, "muted"] : [];
          return <span key={item.key} className="about-sandbox-chip">
            <span>{item.name}</span><span className="about-sandbox-version">{item.version}</span>
            {state && <span className="about-sandbox-chip-note" data-tone={tone}>{state}</span>}
          </span>;
        })}</span> : <Muted>None</Muted>}</Row>;
      })}
    </dl>;

  // The record keeps the chosen access of the primary only: a peer always works without approvals.
  const permission = (kind: AgentKind, role?: string) => role !== "peer" && record.state === "loading" ? <Skeleton width="5.5rem" />
    : role !== "peer" && !full ? <Muted>Permissions unavailable</Muted>
    : role === "peer" || full?.tools?.find(tool => tool.name === kind)?.full_access
      ? <span className="about-sandbox-tag" data-tone="accent">Full access</span>
      // An agent in a chat never asks, whatever access it has.
      : <span className="about-sandbox-tag">{sandbox.launch_mode === "headless" ? "Standard" : "Ask for approval"}</span>;

  const metric = (value: ReactNode, chart: Metric) => <div className="about-sandbox-metric">
    <span>{value}</span><Chart metric={chart} trace={series[chart]} period={period} />
  </div>;
  const running = sandbox.runtime_reachable && !preparing && status.tone !== "danger";
  const resources = !running
    ? <p className="about-sandbox-empty">{preparing ? "Shown once the sandbox is running." : "The sandbox isn't running."}</p>
    : !compute ? <dl className="about-sandbox-rows" aria-busy="true">
      <Row label="Sandbox disk"><Skeleton width="4rem" /></Row><Row label="CPU now"><Skeleton width="4rem" /></Row>
      <Row label="Memory now"><Skeleton width="4rem" /></Row><Row label="Uptime"><Skeleton width="4rem" /></Row>
    </dl>
    : <dl className="about-sandbox-rows">
      <Row label="Sandbox disk">{reading?.disk?.bytes === undefined ? <Muted>Not measured</Muted>
        : metric(measured(gib(reading.disk.bytes), reading.disk.unknown_objects > 0), "disk")}</Row>
      <Row label="CPU now">{compute.vcpu == null ? <Muted>Not measured</Muted> : metric(measured(vcpu(compute.vcpu), partial(compute.cpu_coverage)), "cpu")}</Row>
      <Row label="Memory now">{compute.memory_bytes == null ? <Muted>Not measured</Muted>
        : metric(measured(gib(compute.memory_bytes), partial(compute.memory_coverage)), "ram")}</Row>
      <Row label="Uptime">{uptime(compute.uptime_seconds)}</Row>
    </dl>;

  const checkout = record.state === "loading" ? <Skeleton width="6rem" />
    : !full ? <Muted>Unavailable</Muted>
    : full.checkout_branch ? <>{full.checkout_branch}{full.checkout_commit && <> · <code>{full.checkout_commit.slice(0, 7)}</code></>}</>
    : <Muted>{preparing ? "Not cloned yet" : status.tone === "danger" ? "Not cloned" : "Not recorded"}</Muted>;

  return <Dialog onCancel={onClose} cancelOnEscape centered size="44rem" closeButtonProps={{ "aria-label": "Close" }}
    title={<>{sandbox.display_title} {sandbox.display_title !== sandbox.display_identity?.name && <SandboxBadge sandbox={sandbox} />}</>}
    classNames={{ content: "about-sandbox", inner: "about-sandbox-frame" }}>
    <div className="about-sandbox-summary">
      <p className="about-sandbox-status" data-tone={status.tone}>
        <span className="about-sandbox-dot" aria-hidden="true" /><strong>{status.label}</strong>
        {status.reason && <span className="about-sandbox-reason">{status.reason}</span>}
      </p>
      <p className="about-sandbox-meta">
        <span>created <When value={sandbox.created_at} now={now} />{sandbox.last_activity_at && <> · active <When value={sandbox.last_activity_at} now={now} /></>}</span>
        <Button appearance="list" variant="link" className="about-sandbox-link" onClick={() => void copy()}>{copyStatus === "copied" ? "Copied" : "Copy ID"}</Button>
        {copyStatus === "manual" && <code ref={copyTarget} tabIndex={-1}>{sandbox.id}</code>}
      </p>
    </div>
    <section aria-labelledby="about-sandbox-environment">
      <h3 id="about-sandbox-environment">Environment</h3>
      {environment}
    </section>
    <section aria-labelledby="about-sandbox-agents">
      <h3 id="about-sandbox-agents">{lineup.heading}</h3>
      <dl className="about-sandbox-rows">
        {lineup.lines.map(({ label, agent }) => {
          if (!agent) return <Row key={label} label={label}><Muted>{label === "Peer" ? "Not known yet" : "None"}</Muted></Row>;
          const labels = selectionLabels(catalog, agent);
          return <Row key={label} label={label}>
            <span className="about-sandbox-agent">
              <span>{[AGENTS[agent.kind]?.label ?? agent.kind, labels.model, labels.effort && `${labels.effort} effort`].filter(Boolean).join(" · ")}</span>
              {permission(agent.kind, agent.role)}
            </span>
          </Row>;
        })}
        {chat && <Row label="Controlled from">{chat}</Row>}
        {messenger && <Row label="Messenger">{messengerLabel(messenger)}</Row>}
        {/* Known once the conversation's data arrives; a terminal has no questions. */}
        {sandbox.launch_mode === "headless" && sandbox.session_mode && <Row label="Ask you questions">{sandbox.asks_questions ? "On" : "Off"}</Row>}
      </dl>
    </section>
    <section aria-labelledby="about-sandbox-resources">
      <div className="about-sandbox-heading">
        <h3 id="about-sandbox-resources">Resources</h3>
        {running && compute && timeZone && <span className="about-sandbox-zone">{timeZone}</span>}
      </div>
      {/* Load alongside the statistics subscription. Readings stay visible even if the chart import fails. */}
      {running ? <Suspense fallback={resources}><WithCharts>{resources}</WithCharts></Suspense> : resources}
    </section>
    <section aria-labelledby="about-sandbox-workspace">
      <h3 id="about-sandbox-workspace">Workspace</h3>
      <dl className="about-sandbox-rows">
        <Row label="Repository">{!sandbox.repository_path ? <Muted>None</Muted> : full?.repository_web_url
          ? <a className="about-sandbox-link" href={full.repository_web_url} target="_blank" rel="noreferrer">{sandbox.repository_path}</a>
          : sandbox.repository_path}</Row>
        {sandbox.repository_path && <Row label="Branch">{checkout}</Row>}
      </dl>
    </section>
  </Dialog>;
}

export const aboutSandbox = (sandbox: Session, workspace?: WorkspaceCoordinator, agents?: SandboxAgent[], messenger?: MessengerFields) =>
  (onClose: () => void) => <AboutSandbox onClose={onClose} sandbox={sandbox} workspace={workspace} agents={agents} messenger={messenger} />;
