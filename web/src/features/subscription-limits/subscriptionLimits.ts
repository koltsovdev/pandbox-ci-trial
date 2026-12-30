import { AGENT_KINDS, type AgentKind } from "../../agents";
import { codexCredentialsSaved } from "../auth/codexConnection";
import type { IntegrationStatus, SubscriptionUsage, SubscriptionWindow } from "../../api";

const minute = 60_000;
const hour = 60 * minute;
const day = 24 * hour;
const week = 7 * 24 * 60; // in minutes, as windows are measured

export type AgentLimits = {
  kind: AgentKind;
  plan?: string;
  /** The limits that have not reset yet, the general ones first, then shortest first. */
  windows: SubscriptionWindow[];
  /** The provider answered that it limits nothing. Without it, no windows is no data. */
  unlimited: boolean;
  /** When the oldest shown number was measured; now without any. */
  measuredAt: number;
};

/** The connected subscriptions. */
export function connectedLimits(integrations: IntegrationStatus, now: number): AgentLimits[] {
  const { codex_connection: codex, claude_connection: claude } = integrations;
  const connected: Record<AgentKind, SubscriptionUsage | undefined | false> = {
    // Limits come only with a saved login, also while it recovers and the status says nothing else about it.
    codex: (codexCredentialsSaved(codex) || Boolean(codex.subscription_limits)) && codex.subscription_limits,
    claude: Boolean(claude && claude.state !== "not_connected") && claude?.subscription_limits,
  };
  return AGENT_KINDS.flatMap(kind => {
    const usage = connected[kind];
    if (usage === false) return [];
    const windows = (usage?.windows ?? []).filter(window => Date.parse(window.resets_at) > now);
    const unlimited = usage?.windows.length === 0;
    const measured = unlimited ? [usage.measured_at] : windows.map(window => window.measured_at);
    return [{ kind, windows, plan: planName(usage?.plan), unlimited, measuredAt: Math.min(now, ...measured.map(at => Date.parse(at))) }];
  });
}

const planNames: Record<string, string> = {
  free: "Free", go: "Go", plus: "Plus", pro: "Pro", prolite: "Pro", promax: "Pro",
  team: "Business", business: "Business", self_serve_business_prolite: "Business", self_serve_business_usage_based: "Business",
  enterprise: "Enterprise", enterprise_cbp_automation: "Enterprise", enterprise_cbp_usage_based: "Enterprise",
  edu: "Edu", edu_plus: "Edu", edu_pro: "Edu",
};
function planName(plan = "") { return Object.hasOwn(planNames, plan) ? planNames[plan] : undefined; }

/** The general weekly limit, the only one the line shows. */
export function weekly({ windows }: AgentLimits) {
  return windows.find(window => !window.scope && window.duration_minutes === week);
}

export function nearlyUsed(window: SubscriptionWindow) { return window.used_percent >= 90; }

/** Time to the reset in one unit: 40m, 45h, 5d. */
export function shortReset(window: SubscriptionWindow, now: number) {
  return shortTime(Date.parse(window.resets_at) - now);
}

function shortTime(left: number) {
  if (left < hour) return `${Math.max(1, Math.floor(left / minute))}m`;
  return left < 2 * day ? `${Math.floor(left / hour)}h` : `${Math.floor(left / day)}d`;
}

/** Time to the reset in up to two units: 40m, 3h 5m, 1d 21h. */
export function longReset(window: SubscriptionWindow, now: number) {
  const left = Math.max(minute, Date.parse(window.resets_at) - now);
  const parts = left < day
    ? [[Math.floor(left / hour), "h"], [Math.floor(left % hour / minute), "m"]]
    : [[Math.floor(left / day), "d"], [Math.floor(left % day / hour), "h"]];
  return parts.filter(([value]) => value).map(([value, unit]) => `${value}${unit}`).join(" ");
}

export function windowName(kind: AgentKind, { scope, duration_minutes: minutes }: SubscriptionWindow) {
  // Claude Code reports a key in place of the model's name.
  if (scope) return kind === "claude" ? "Model limit" : scope;
  if (minutes === week) return "Week";
  const [value, unit] = minutes % (24 * 60) === 0 ? [minutes / (24 * 60), "day"]
    : minutes % 60 === 0 ? [minutes / 60, "hour"] : [minutes, "minute"];
  return `${value} ${unit}${value === 1 ? "" : "s"}`;
}

/** Tells apart the limits of a model that has several: 5h, 7d. */
export function sameNameSuffix({ scope, duration_minutes: minutes }: SubscriptionWindow, windows: SubscriptionWindow[]) {
  return scope && windows.filter(window => window.scope === scope).length > 1 ? shortTime(minutes * minute) : undefined;
}

/** The age of the numbers, once it is over an hour. Claude Code reports them only in chats. */
export function measurementAge({ kind, measuredAt }: AgentLimits, now: number) {
  const age = now - measuredAt;
  if (age <= hour) return undefined;
  return `${kind === "claude" ? "Last reported by chat" : "Updated"} ${age < day ? `${Math.floor(age / hour)}h` : `${Math.floor(age / day)}d`} ago`;
}
