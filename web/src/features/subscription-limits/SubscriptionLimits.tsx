import { useEffect, useRef, useState } from "react";
import { AgentMark } from "../../AgentMark";
import { AGENTS } from "../../agents";
import type { IntegrationStatus } from "../../api";
import { Tooltip } from "../../ui/Tooltip";
import { connectedLimits, longReset, measurementAge, nearlyUsed, sameNameSuffix, shortReset, weekly, windowName, type AgentLimits } from "./subscriptionLimits";
import "./subscription-limits.css";

const clockInterval = 15_000;

/** How much of each connected subscription is used, in the sidebar's bottom row. */
export function SubscriptionLimits({ integrations }: { integrations: IntegrationStatus }) {
  const [now, setNow] = useState(() => Date.now());
  const agents = connectedLimits(integrations, now);
  const shown = agents.length > 0;
  useEffect(() => {
    if (!shown) return;
    setNow(Date.now());
    const timer = window.setInterval(() => setNow(Date.now()), clockInterval);
    return () => window.clearInterval(timer);
  }, [shown]);
  // A mouse and the keyboard open the details as any tooltip. A tap decides alone, until the next one.
  const [tapped, setTapped] = useState<boolean>();
  const button = useRef<HTMLButtonElement>(null);
  useEffect(() => {
    if (!tapped) return;
    const close = (event: PointerEvent) => {
      if (!(event.target instanceof Node && button.current?.contains(event.target))) setTapped(false);
    };
    document.addEventListener("pointerdown", close);
    return () => document.removeEventListener("pointerdown", close);
  }, [tapped]);
  if (!shown) return null;
  const summary = agents.map(agent => {
    const week = weekly(agent);
    return `${AGENTS[agent.kind].label} ${week ? `${week.used_percent}% used` : "no weekly data"}`;
  }).join(", ");
  return <Tooltip label={<LimitDetails agents={agents} now={now} />} opened={tapped} touch={false}>
    <button ref={button} type="button" className="subscription-limits" aria-label={`Subscription limits: ${summary}`}
      onPointerEnter={event => { if (event.pointerType === "mouse") setTapped(undefined); }} onBlur={() => setTapped(undefined)}
      onPointerUp={event => { if (event.pointerType !== "mouse") setTapped(open => !open); }}>
      {agents.map(agent => {
        const week = weekly(agent);
        return <span className="subscription-limit" key={agent.kind}>
          <span>
            <AgentMark kind={agent.kind} size="limit" />
            {week ? <strong data-nearly-used={nearlyUsed(week) || undefined}>{week.used_percent}%</strong> : "—"}
          </span>
          {week && <span>{shortReset(week, now)}</span>}
        </span>;
      })}
    </button>
  </Tooltip>;
}

function LimitDetails({ agents, now }: { agents: AgentLimits[]; now: number }) {
  return <span className="subscription-limit-details">
    {agents.map(agent => {
      const { kind, plan, windows, unlimited } = agent;
      const age = measurementAge(agent, now);
      return <span className="subscription-limit-agent" key={kind}>
        <span className="subscription-limit-row subscription-limit-heading">
          <span><AgentMark kind={kind} size="header" /><strong>{AGENTS[kind].label}</strong>{plan && <span>{plan}</span>}</span>
          {windows.length > 0 && <><span>used</span><span>resets in</span></>}
        </span>
        {windows.map(window => <span className="subscription-limit-row" key={`${window.duration_minutes} ${window.scope}`} data-nearly-used={nearlyUsed(window) || undefined}>
          <span className="subscription-limit-name"><span>{windowName(kind, window)}</span><span>{sameNameSuffix(window, windows)}</span></span>
          <span className="subscription-limit-bar" aria-hidden="true"><span style={{ width: `${window.used_percent}%` }} /></span>
          <strong>{window.used_percent}%</strong>
          <span>{longReset(window, now)}</span>
        </span>)}
        {!windows.length && <span className="subscription-limit-note">{unlimited ? "No limits reported" : "No data yet"}</span>}
        {age && <span className="subscription-limit-note">{age}</span>}
      </span>;
    })}
  </span>;
}
