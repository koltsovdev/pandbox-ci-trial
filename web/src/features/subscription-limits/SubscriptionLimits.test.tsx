// @vitest-environment jsdom
import "@testing-library/jest-dom/vitest";
import { MantineProvider } from "@mantine/core";
import { act, cleanup, render as renderComponent, screen } from "@testing-library/react";
import type { ReactElement } from "react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import type { IntegrationStatus, SubscriptionUsage, SubscriptionWindow } from "../../api";
import { SubscriptionLimits } from "./SubscriptionLimits";
import { connectedLimits, longReset, measurementAge, shortReset, windowName } from "./subscriptionLimits";

const now = Date.parse("2026-03-04T12:00:00Z");
const minutes = 60_000, hours = 60 * minutes, days = 24 * hours;
const week = 7 * 24 * 60;

function limit(used_percent: number, resetsIn: number, duration_minutes = week, age = 0): SubscriptionWindow {
  return { duration_minutes, used_percent, resets_at: new Date(now + resetsIn).toISOString(), measured_at: new Date(now - age).toISOString() };
}
const usage = (windows?: SubscriptionWindow[] | null) => windows ? { measured_at: windows[0]?.measured_at ?? new Date(now).toISOString(), windows } : undefined;
function status(codex?: SubscriptionWindow[] | null, claude?: SubscriptionWindow[] | null): IntegrationStatus {
  return {
    gitlab: true,
    codex_connection: codex === undefined ? { state: "not_connected", can_launch: false }
      : { state: "connected", can_launch: true, credentials_saved: true, subscription_limits: usage(codex) },
    claude_connection: claude === undefined ? { state: "not_connected", can_launch: false, revision: 0 }
      : { state: "verified", can_launch: true, revision: 1, subscription_limits: usage(claude) },
  };
}
const render = (view: ReactElement) => renderComponent(view, { wrapper: ({ children }) => <MantineProvider env="test">{children}</MantineProvider> });
const codexUsage = (usage: Partial<SubscriptionUsage>): IntegrationStatus => {
  const integrations = status([]);
  Object.assign(integrations.codex_connection.subscription_limits!, usage);
  return integrations;
};
const line = () => screen.queryByRole("button")?.textContent;

beforeEach(() => {
  vi.useFakeTimers({ now });
  vi.stubGlobal("matchMedia", vi.fn().mockReturnValue({ matches: false, addEventListener: vi.fn(), removeEventListener: vi.fn() }));
});
afterEach(() => { cleanup(); vi.useRealTimers(); vi.unstubAllGlobals(); });

it("shows each connected subscription and nothing without one", () => {
  const view = render(<SubscriptionLimits integrations={status()} />);
  expect(view.container.querySelector("button")).toBeNull();
  view.rerender(<SubscriptionLimits integrations={status([limit(82, 45 * hours)], [limit(22, 5 * days + 10 * hours)])} />);
  expect(line()).toBe("82%45h22%5d");
  expect(screen.getByRole("button")).toHaveAccessibleName("Subscription limits: Codex 82% used, Claude Code 22% used");
  view.rerender(<SubscriptionLimits integrations={status(undefined, [limit(0, 5 * days)])} />);
  expect(line()).toBe("0%5d");
  view.rerender(<SubscriptionLimits integrations={status([limit(82, 45 * hours)], null)} />);
  expect(line()).toBe("82%45h—");
  expect(screen.getByRole("button")).toHaveAccessibleName("Subscription limits: Codex 82% used, Claude Code no weekly data");
});

it("always shows the general weekly limit and marks it alone when nearly used", () => {
  const model = { ...limit(95, 3 * days), scope: "model" };
  const view = render(<SubscriptionLimits integrations={status([limit(100, 40 * minutes, 300), limit(89, 3 * days), model])} />);
  expect(line()).toBe("89%3d");
  expect(screen.getByText("89%")).not.toHaveAttribute("data-nearly-used");
  view.rerender(<SubscriptionLimits integrations={status([limit(20, 40 * minutes, 300), limit(90, 3 * days)])} />);
  expect(screen.getByText("90%")).toHaveAttribute("data-nearly-used");
  view.rerender(<SubscriptionLimits integrations={status([limit(20, 40 * minutes, 300), model])} />);
  expect(line()).toBe("—");
  expect(screen.getByRole("button")).toHaveAccessibleName("Subscription limits: Codex no weekly data");
});

it("counts down by itself and drops a limit that has reset", () => {
  render(<SubscriptionLimits integrations={status([limit(82, 2 * minutes)])} />);
  expect(line()).toBe("82%2m");
  act(() => { vi.advanceTimersByTime(minutes); });
  expect(line()).toBe("82%1m");
  act(() => { vi.advanceTimersByTime(minutes); });
  expect(line()).toBe("—");
});

it("opens every limit on keyboard focus and closes with Escape", async () => {
  vi.useRealTimers();
  const at = Date.now() - now; // the shared fixtures, moved to the real clock
  const shifted = (window: SubscriptionWindow) => ({ ...window,
    resets_at: new Date(Date.parse(window.resets_at) + at + minutes / 2).toISOString(), measured_at: new Date(Date.parse(window.measured_at) + at).toISOString() });
  render(<SubscriptionLimits integrations={status(
    [limit(5, 3 * hours + 5 * minutes, 300), limit(82, 45 * hours), { ...limit(7, 2 * hours, 300), scope: "Spark" }, { ...limit(8, 3 * days), scope: "Spark" }].map(shifted),
    [limit(22, 5 * days, week, 3 * hours), { ...limit(94, 5 * days), scope: "264d05e766ec" }].map(shifted))} />);
  expect(screen.queryByRole("tooltip")).not.toBeInTheDocument();
  act(() => screen.getByRole("button").focus());
  const details = await screen.findByRole("tooltip");
  expect(details).toHaveTextContent(/^Codexusedresets in5 hours5%3h 5mWeek82%1d 21hSpark5h7%2hSpark7d8%3dClaude Codeusedresets inWeek22%5dModel limit94%5dLast reported by chat 3h ago$/);
  expect([...details.querySelectorAll("[data-nearly-used]")].map(row => row.textContent)).toEqual(["Model limit94%5d"]);
  act(() => { document.dispatchEvent(new KeyboardEvent("keydown", { key: "Escape", bubbles: true })); });
  await vi.waitFor(() => expect(screen.queryByRole("tooltip")).not.toBeInTheDocument());
});

it("tells an answer without limits from no data", async () => {
  vi.useRealTimers();
  const answered = codexUsage({ plan: "enterprise", measured_at: new Date().toISOString() });
  render(<SubscriptionLimits integrations={{ ...answered, claude_connection: status(null, null).claude_connection }} />);
  expect(line()).toBe("——");
  act(() => screen.getByRole("button").focus());
  expect(await screen.findByRole("tooltip")).toHaveTextContent(/^CodexEnterpriseNo limits reportedClaude CodeNo data yet$/);
});

it("shows the plans it knows", () => {
  const plan = (plan?: string) => connectedLimits(codexUsage({ plan }), now)[0].plan;
  expect(["free", "go", "plus", "pro", "prolite", "promax", "team", "business", "enterprise", "edu"].map(plan))
    .toEqual(["Free", "Go", "Plus", "Pro", "Pro", "Pro", "Business", "Business", "Enterprise", "Edu"]);
  expect(["self_serve_business_prolite", "self_serve_business_usage_based", "enterprise_cbp_automation", "enterprise_cbp_usage_based", "edu_plus", "edu_pro"].map(plan))
    .toEqual(["Business", "Business", "Enterprise", "Enterprise", "Edu", "Edu"]);
  expect([undefined, "unknown", "constructor"].map(plan)).toEqual([undefined, undefined, undefined]);
});

it("names times, windows and ages", () => {
  const short = (left: number) => shortReset(limit(1, left), now);
  expect([20_000, 59 * minutes, hours, 48 * hours - 1, 48 * hours, 6 * days].map(short)).toEqual(["1m", "59m", "1h", "47h", "2d", "6d"]);
  const long = (left: number) => longReset(limit(1, left), now);
  expect([20_000, 40 * minutes, 3 * hours, 24 * hours, 45 * hours].map(long)).toEqual(["1m", "40m", "3h", "1d", "1d 21h"]);
  expect([300, 60, week, 1440, 43200, 45].map(value => windowName("codex", limit(1, 1, value)))).toEqual(["5 hours", "1 hour", "Week", "1 day", "30 days", "45 minutes"]);
  const age = (...windows: SubscriptionWindow[]) => connectedLimits(status(windows, windows), now).map(agent => measurementAge(agent, now));
  expect(age(limit(1, 1, week, hours))).toEqual([undefined, undefined]);
  expect(age(limit(1, 1), limit(1, 1, 300, 3.5 * hours))).toEqual(["Updated 3h ago", "Last reported by chat 3h ago"]);
  expect(age(limit(1, -1, week, 3 * hours))).toEqual([undefined, undefined]); // it has reset: nothing is shown
  expect(age(limit(1, 1, week, 50 * hours))).toEqual(["Updated 2d ago", "Last reported by chat 2d ago"]);
});
