import { expect, it } from "vitest";
import type { OwnerView, Repository, Session, TerminalResource } from "../../api";
import { orderSidebarSessions, sectionActivity, sessionSections } from "./sections";

const view: OwnerView = { hidden_feed_sources: [], session_show: "pairs", group_by_repository: true };
const sandbox = (id: string, fields: Partial<Session> = {}) => ({
  id, display_title: id, created_at: "2026-10-01T10:00:00Z", status: "ready", ...fields,
} as Session);
const options = { selectedSandbox: null, groups: [], repositories: [], view };
const ids = (rows: Session[]) => rows.map(s => s.id);

it("orders repositories naturally and keeps separate keys for missing and unknown repositories", () => {
  const { sections } = sessionSections({ ...options, sandboxes: [
    sandbox("unknown", { repository_id: "2" }), sandbox("no repo"),
    sandbox("resolved", { repository_id: "1" }), sandbox("known", { repository_path: "team/repo2" }),
  ], repositories: [{ id: "1", path_with_namespace: "team/repo11" } as Repository] });
  expect(sections.map(s => s.key)).toEqual(["repository:team/repo2", "repository:team/repo11", "repository_unavailable", "no_repository"]);
});

it("retains empty groups, orders each group and only titles Other when there are groups", () => {
  const data = { ...options, view: { ...view, session_group: "groups", session_order: "name" } as OwnerView,
    sandboxes: [sandbox("c"), sandbox("b"), sandbox("a")] };
  const groups = [{ id: "empty", name: "Z", session_ids: [] }, { id: "g", name: "A", session_ids: ["b", "a"] }];
  expect(sessionSections(data).sections[0].title).toBeUndefined();
  const { sections } = sessionSections({ ...data, groups });
  expect(sections.map(s => [s.title, ids(s.sessions)])).toEqual([["Z", []], ["A", ["a", "b"]], ["Other", ["c"]]]);
  const full = { ...data, groups, sandboxes: data.sandboxes.slice(1) };
  expect(sessionSections(full).sections).toHaveLength(2);
  expect(sessionSections({ ...full, showEmptyOther: true }).sections.at(-1)?.key).toBe("other");
});

it("keeps selected and creating sessions and ignores the old mode filter", () => {
  const automatic = { service_controlled: true };
  const data = { ...options, selectedSandbox: "open", creatingID: "new", sandboxes: [
    sandbox("open", automatic), sandbox("hidden", automatic), sandbox("new", automatic),
    sandbox("starting", { ...automatic, status: "provisioning" }), sandbox("solo", { session_mode: "solo" }),
  ] };
  const result = sessionSections(data);
  expect(result.hidden).toBe(1);
  expect(ids(result.sessions)).toEqual(["open", "new", "starting", "solo"]);
  expect(result.sessions.filter(result.creating).map(s => s.id)).toEqual(["new", "starting"]);
  expect(sessionSections({ ...data, view: { ...view, show_automatic: true } }).hidden).toBe(0);
});

it("freezes order by ID without freezing session data", () => {
  const rows = [sandbox("a", { last_activity_at: "2026-11-20T10:00:00Z" }), sandbox("b", { created_at: "2026-11-01T10:00:00Z" })];
  expect(ids(orderSidebarSessions(rows, "created"))).toEqual(["b", "a"]);
  expect(ids(orderSidebarSessions(rows, "activity"))).toEqual(["a", "b"]);
  expect(orderSidebarSessions(rows, "activity", ["b", "a"])[1]).toBe(rows[0]);
});

it("counts waiting and active sandboxes once and ignores shell processes", () => {
  const sessions = [sandbox("one", { launch_mode: "headless", open_questions: [1, 2] }),
    sandbox("two", { launch_mode: "headless", conversation_activity: { working: true } }), sandbox("agent"), sandbox("shell"),
    sandbox("command", { launch_mode: "headless", conversation_activity: { working: false, background: true } }),
    sandbox("quiet", { launch_mode: "headless", conversation_activity: { working: false } })];
  const tab = { launch_kind: "codex", state: "running", agent: { activity: "working" } } as TerminalResource;
  expect(sectionActivity(sessions, { agent: [tab, tab], shell: [{ ...tab, launch_kind: "terminal" }] }))
    .toEqual({ waiting: 1, active: 3 });
});
