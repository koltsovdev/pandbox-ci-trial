import { expect, it } from "vitest";
import type { Session } from "../../api";
import type { Statistics } from "../statistics/types";
import { agentLineup, axisCeiling, environmentDifference, messengerLabel, relativeTime, sandboxSeries, sandboxStatus, uptime } from "./aboutSandboxModel";

const session = (fields: Partial<Session>) => ({ id: "s", status: "ready", capabilities: [], created_at: "2026-12-09T00:00:00Z",
  ready_for_work: true, runtime_reachable: true, ...fields }) as Session;

it.each([
  [{}, { label: "Ready", tone: "success" }],
  [{ status: "provisioning", provisioning_phase: "prepare_repository", ready_for_work: false, runtime_reachable: false },
    { label: "Preparing", tone: "accent", reason: "Cloning the repository" }],
  [{ status: "provisioning", provisioning_phase: "something_new" }, { label: "Preparing", tone: "accent", reason: undefined }],
  [{ ready_for_work: false, runtime_reachable: false }, { label: "Stopped", tone: "muted", reason: "The sandbox isn't running." }],
  [{ ready_for_work: false }, { label: "Preparing", tone: "accent", reason: "Preparing the project" }],
  [{ status: "failed", failure: " The selected GitLab repository is unavailable. ", runtime_reachable: false },
    { label: "Failed", tone: "danger", reason: "The selected GitLab repository is unavailable." }],
  [{ status: "deleting" }, { label: "Closing", tone: "muted" }],
] as [Partial<Session>, object][])("status %#", (fields, expected) => {
  expect(sandboxStatus(session(fields))).toEqual(expected);
});

it("says how long ago and how long running in short words", () => {
  const now = Date.parse("2026-12-09T12:00:00Z");
  expect(["2026-12-09T11:59:40Z", "2026-12-09T11:55:00Z", "2026-12-09T09:10:00Z", "2026-12-08T10:00:00Z", "2026-12-07T09:20:00Z"]
    .map(at => relativeTime(at, now))).toEqual(["just now", "5 min ago", "2 h ago", "yesterday", "2 days ago"]);
  expect([300, 6 * 3600 + 12 * 60, (2 * 24 + 3) * 3600].map(uptime)).toEqual(["5 min", "6 h 12 min", "2 d 3 h"]);
});

it("lists what a profile's ready environment adds, changes and removes, by component name", () => {
  const recorded = { tools: [{ id: "codex", version: "0.160.0" }, { id: "python", version: "3.14.0" }],
    services: [{ id: "redis", version: "7.4.1", image: "redis" }] };
  const ready = { tools: [{ id: "codex", version: "0.160.0" }, { id: "python", version: "3.15.0" }, { id: "go", version: "1.26.2" }],
    services: [], browser: { id: "playwright-chromium", version: "1.55.1" } };
  expect(environmentDifference(recorded, ready).map(change => [change.kind, change.text])).toEqual([
    ["changed", "Python 3.14.0 → 3.15.0"], ["added", "+ Go 1.26.2"], ["added", expect.stringMatching(/^\+ .*Playwright.* 1\.55\.1$/)],
    ["removed", "− Redis 7.4.1"]]);
  expect(environmentDifference(recorded, recorded)).toEqual([]);
});

it("keeps this sandbox's CPU in vCPU and memory and disk in GiB, breaks the line across collectors, and rounds the axis up", () => {
  const point = (minute: number, vcpu: number | undefined, gibibytes: number, generation = 1) => ({ captured_at: `2026-12-09T11:${String(minute).padStart(2, "0")}:00Z`,
    cpu_percent: 10, cpus: 8, memory_bytes: 1, memory_total_bytes: 2, sandbox_vcpu: vcpu, sandbox_memory_bytes: gibibytes * 1024 ** 3, manager_generation: generation });
  const history = { compute: { step_seconds: 30, points: [point(0, 0.4, 1.5), point(1, undefined, 1.5), point(2, 1.74, 1.7, 3)] },
    sandbox_disk: { step_seconds: 300, points: [{ captured_at: "2026-12-09T11:00:00Z", sandbox: { bytes: 3.4 * 1024 ** 3, unknown_objects: 1 } }] } } as unknown as Statistics;
  const series = sandboxSeries(history);
  expect(series.cpu.points.map(item => [item.value, item.reading, item.breakBefore])).toEqual([[0.4, "0.40 vCPU", false], [1.74, "1.74 vCPU", true]]);
  expect(series.ram.points.map(item => item.reading)).toEqual(["1.5 GiB", "1.7 GiB"]);
  expect(series.disk.points.map(item => item.reading)).toEqual(["≥ 3.4 GiB"]);
  expect([series.cpu.capacity, series.ram.capacity, series.cpu.step, series.disk.step]).toEqual([3, 2, 30_000, 300_000]);
  expect([axisCeiling(0.46), axisCeiling(3.4), axisCeiling(0.2), axisCeiling(0)]).toEqual([0.6, 4, 0.3, undefined]);
});

it.each([
  [{}, "Off"],
  [{ messenger: "on" as const }, "All"],
  [{ messenger: "on" as const, messenger_scope: "project" as const }, "This project"],
  [{ messenger: "unsupported" as const }, "Not supported"],
])("names the messenger's position %j as %s", (fields, label) => {
  expect(messengerLabel(fields)).toBe(label);
});

it("keeps a pair a pair while its participants are not known: the primary from the selection, the peer not yet known", () => {
  const selection = { kind: "codex" as const, model: "gpt-6.1-sol", effort: "high" };
  expect(agentLineup({ session_mode: "pair", agent_selection: selection })).toEqual({ heading: "Agent pair", lines: [
    { label: "Primary", agent: { role: "primary", ...selection } }, { label: "Peer", agent: undefined }] });
});
