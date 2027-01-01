// @vitest-environment jsdom
import "@testing-library/jest-dom/vitest";
import { MantineProvider } from "@mantine/core";
import { act, cleanup, fireEvent, render, screen, waitFor, within, type RenderOptions } from "@testing-library/react";
import { createRef, type ReactNode } from "react";
import { afterEach, expect, it, vi } from "vitest";
import answers from "../../../../internal/mobileview/testdata/feed_answers.json";
import { api, APIError } from "../../api";
import type { Expansion } from "./HistoryCard";
import { HistoryRowContent } from "./HistoryRow";
import { closedOf, limit } from "../questions/questions.test.fixtures";
import { createDrafts, QuestionsContext, type Questions } from "../questions/questionsContext";
import { filterFeed, projectFeed, withPendingRows, type FeedPost } from "./projectFeed";
import type { HistoryEvent } from "./types";

afterEach(() => {
  cleanup();
  vi.useRealTimers();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

const peer = { conversation_id: "pair", at: "2026-12-01T21:00:00Z", role: "peer", agent: "claude" } as const;
const message: HistoryEvent = {
  ...peer, seq: 1, type: "message", data: { from: "peer", to: "primary", text: "The checksum matches." },
  placement: { anchor_seq: 1, anchor_kind: "text", part: "text" },
};
const outcome: HistoryEvent = {
  ...peer, seq: 2, type: "agent.turn", data: { status: "completed", duration_ms: 1200 },
  placement: { anchor_seq: 1, anchor_kind: "text", part: "outcome" },
};

function renderRow(row: FeedPost, pair = false, options: RenderOptions = {}, open: string[] = []) {
  vi.stubGlobal("matchMedia", () => ({ matches: false, addEventListener: vi.fn(), removeEventListener: vi.fn() }));
  const expansion: Expansion = { expandedSections: new Set(open), setOpen: vi.fn(), setExpandedCard: vi.fn() };
  const viewport = createRef<HTMLDivElement>();
  const content = (row: FeedPost) => <MantineProvider env="test">
    <div ref={viewport}><HistoryRowContent row={row} sandbox="pair" active pair={pair} expansion={expansion}
      agents={new Map()} viewport={viewport} showOriginal={vi.fn()} /></div>
  </MantineProvider>;
  const { rerender } = render(content(row), options);
  return (next: FeedPost) => rerender(content(next));
}

it("labels a completed peer bubble when its message is filtered out", async () => {
  const posts = projectFeed([message, outcome]);
  const rerender = renderRow(posts[0], true);
  const activity = screen.getByRole("article", { name: "Claude Code activity" });
  expect(within(activity).getByText("The checksum matches.")).toBeVisible();
  expect(within(activity).queryByText("Done", { exact: true })).toBeNull();

  const [filtered] = filterFeed(posts, new Set(["peers"]));
  rerender(filtered);
  expect(within(activity).queryByText("The checksum matches.")).toBeNull();
  expect(within(activity).getByText("Done", { exact: true })).toBeVisible();
  const check = within(activity).getByRole("button", { name: "Turn done" });
  expect(check).toHaveTextContent("✓");
  fireEvent.focus(check);
  const tooltip = within(await screen.findByRole("tooltip"));
  expect(tooltip.getByText("Execution time")).toBeVisible();
  expect(tooltip.getByText("1.2s")).toBeVisible();
});

it("says in one line how many calls there are, which one runs and for how long", () => {
  vi.useFakeTimers({ now: Date.parse(peer.at) + 10_000 });
  const call = (seq: number, phase: string, seconds: number, data: HistoryEvent["data"]): HistoryEvent => ({
    ...peer, seq, turn_id: "turn", type: "agent.tool", at: new Date(Date.parse(peer.at) + seconds * 1000).toISOString(),
    data: { tool_id: `tool-${phase === "started" ? seq : seq - 1}`, phase, name: "Bash", ...data },
    placement: { anchor_seq: 1, anchor_kind: "text", part: phase === "started" ? "tool_start" : "tool_result", tool_start_seq: phase === "started" ? seq : seq - 1 } });
  const events = [message, call(3, "started", 1, { input: "make" }), call(4, "completed", 4, { exit_code: 2 }),
    call(5, "started", 6, { input: "tail -n 200 bot.log", description: "Check the bot log" })];
  const receipts = new Map([[6, Date.parse(peer.at) + 11_000]]);
  const row = (...more: HistoryEvent[]) => projectFeed([...events, ...more], [], undefined, true, receipts)[0];
  const text = () => document.querySelector(".history-bubble summary")?.textContent;
  const rerender = renderRow(row());
  expect(text()).toBe("2 calls, 1 failed·Check the bot log0:04");
  const blocks = document.querySelector("summary .activity-indicator.working");
  expect(blocks).toHaveAttribute("aria-hidden", "true");
  expect(blocks?.children).toHaveLength(9);
  act(() => { vi.advanceTimersByTime(1000); });
  expect(text()).toBe("2 calls, 1 failed·Check the bot log0:05");

  const end = call(6, "completed", 11, {});
  rerender(row(end));
  expect(text()).toBe("2 calls, 1 failed·Check the bot log0:05");
  act(() => { vi.advanceTimersByTime(1001); });
  expect(text()).toBe("2 calls, 1 failed·Thinking0:01");
  rerender(row(end, { ...peer, seq: 7, type: "agent.stream", data: { state: "reconnecting" } }));
  expect(text()).toBe("2 calls, 1 failed·Reconnecting");
  rerender(row(end, { ...outcome, turn_id: "turn", seq: 8 }));
  expect(text()).toBe("Tool calls · 2 · 1 failed · 10 s");
  expect(document.querySelector(".activity-indicator")).toBeNull();
});

it("names a call in the open list as in the line, with its tool and its command", () => {
  vi.useFakeTimers({ now: Date.parse(peer.at) });
  const start: HistoryEvent = { ...peer, seq: 3, type: "agent.tool", turn_id: "turn",
    data: { tool_id: "tool", phase: "started", name: "Bash", input: '{"command":"tail -n 200 bot.log"}', description: "Check the bot log" },
    placement: { anchor_seq: 1, anchor_kind: "text", part: "tool_start" } };
  const [row] = projectFeed([message, start]);
  const rerender = renderRow(row, false, {}, [`${row.key}/tools`]);
  expect(screen.getByText("Tool calls · 1")).toBeVisible();
  const call = within(screen.getByRole("listitem"));
  expect(call.getByText("Check the bot log").querySelector(".activity-indicator.working")).toBeInTheDocument();
  expect(call.getByText("tail -n 200 bot.log")).toBeVisible();
  const status = call.getByText("Bash ·").parentElement;
  expect(status).toHaveTextContent(/^Bash · in progress$/);
  act(() => { vi.advanceTimersByTime(1000); });
  expect(status).toHaveTextContent(/^Bash · in progress · 0:01$/);
  rerender(projectFeed([message, start, { ...peer, seq: 4, type: "agent.stream", data: { state: "reconnecting" } }])[0]);
  expect(status).toHaveTextContent(/^Bash · Connection to the agent lost/);
  expect(status).not.toHaveTextContent("0:01");
});

it("shows the full file path below the short name", () => {
  const [row] = projectFeed([message, { ...peer, seq: 3, type: "agent.tool", turn_id: "turn",
    data: { phase: "started", name: "Read", input: '{"file_path":"/workspace/repo/config.go"}' },
    placement: { anchor_seq: 1, anchor_kind: "text", part: "tool_start" } }]);
  renderRow(row, false, {}, [`${row.key}/tools`]);
  expect(screen.getByText("Read config.go")).toBeVisible();
  expect(screen.getByText("/workspace/repo/config.go")).toBeVisible();
});

it("does not open the line of an agent that has made no call", () => {
  const [row] = projectFeed([{ ...peer, seq: 1, turn_id: "turn", type: "agent.turn", data: { phase: "started" },
    placement: { anchor_seq: 1, anchor_kind: "standalone", part: "root" } }]);
  renderRow(row);
  const activity = screen.getByRole("article", { name: "Claude Code activity" });
  expect(within(activity).getByText("Thinking")).toBeVisible();
  expect(activity.querySelector("summary")).toBeNull();
});

const attachments = [{ file: "verification.txt" }, { file: "preview.png" }];
const attachmentBlock = "\n\n[Attached files — read them to see the content]\n" +
  "- /workspace/attachments/verification.txt\n- /workspace/attachments/preview.png\n";

function inputRow(text: string, files: readonly { file: string; size?: number; state?: string }[] = attachments) {
  return projectFeed([{
    conversation_id: "pair", seq: 1, at: peer.at, type: "user.input",
    data: { message_id: "stored", to: "primary", text, attachments: files },
  }])[0];
}

it.each(["", "Please verify the archives."])("shows each attachment once and only the user text %j", text => {
  renderRow(inputRow(text + attachmentBlock));
  const row = within(screen.getByRole("article", { name: "User event" }));
  if (text) expect(row.getByText(text)).toBeVisible();
  expect(row.queryByText(/Attached files — read them/)).toBeNull();
  expect(row.queryByText(/\/workspace\/attachments\//)).toBeNull();
  expect(row.getByRole("button", { name: "Open verification.txt" })).toBeVisible();
  expect(row.getByRole("button", { name: "Open preview.png" })).toBeVisible();
  expect(within(row.getByRole("list", { name: "Files" })).getAllByRole("listitem")).toHaveLength(2);
});

it.each([
  ["reordered files", attachmentBlock, [...attachments].reverse()],
  ["one leading newline", attachmentBlock.slice(1), attachments],
  ["text after the block", `${attachmentBlock}The user wrote this.`, attachments],
])("preserves non-matching text with %s", (_, text, files) => {
  renderRow(inputRow(`Keep this note.${text}`, files));
  const row = within(screen.getByRole("article", { name: "User event" }));
  expect(row.getByText(/Keep this note\./)).toBeVisible();
  expect(row.getByText(/Attached files — read them/)).toBeVisible();
  expect(row.getByText("/workspace/attachments/verification.txt")).toBeVisible();
});

const png = Uint8Array.from([0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 0, 0, 0, 13, 0x49, 0x48, 0x44, 0x52]);
const svg = '<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>';
const contents: Record<string, BlobPart> = {
  "screen-1.png": png, "screen-2.png": png, "build.log": "step 1 ok\n<b>not markup</b>\n",
  "report.pdf": "%PDF-1.7", "diagram.svg": svg, "disguised.png": svg,
};

function serveFiles(fail: (name: string) => unknown = () => undefined) {
  const requests: string[] = [];
  vi.spyOn(api, "sessionFile").mockImplementation(async (_, name) => {
    requests.push(name);
    const error = fail(name);
    if (error) throw error;
    return new Blob([contents[name]]);
  });
  const saved: string[] = [];
  vi.stubGlobal("URL", Object.assign(Object.create(URL), { createObjectURL: () => "blob:saved", revokeObjectURL: vi.fn() }));
  vi.spyOn(HTMLAnchorElement.prototype, "click").mockImplementation(function (this: HTMLAnchorElement) { saved.push(this.download); });
  return { requests, saved };
}

it("keeps the display name when history replaces a pending file and downloads by its stored name", async () => {
  const { requests, saved } = serveFiles();
  const ref = "12345678-1234-4abc-bdef-123456789abc";
  const name = "report.pdf";
  const file = `web-${ref}-1-${name}`;
  const pending = {
    sends: [{ ref, localKey: "pending", key: "send", at: peer.at, text: "", phase: "admitted" as const, messageID: "stored",
      attachments: [{ id: "file", name, file, size: 10, image: false, state: "uploaded" as const }] }],
    aliases: new Map(), retry: vi.fn(), restore: vi.fn(),
  };
  const [local] = withPendingRows([], [], "pair", pending, true);
  const rerender = renderRow(local);
  const button = () => screen.getByRole("button", { name: "Download report.pdf" });
  expect(button()).toBeVisible();
  const event: HistoryEvent = { conversation_id: "pair", seq: 1, at: peer.at, type: "user.input",
    data: { message_id: "stored", to: "primary", text: "", attachments: [{ file, name }] } };
  const [stored] = withPendingRows(projectFeed([event]), [event], "pair", pending, true);
  expect(stored.key).toBe(local.key);
  expect(stored.local).toBeUndefined();
  rerender(stored);
  fireEvent.click(button());
  await waitFor(() => expect(saved).toEqual([name]));
  expect(requests).toEqual([file]);
});

const viewer = () => within(screen.getByRole("dialog"));

it("shows a card per file type and steps through images, text and other files in the viewer", async () => {
  const { saved } = serveFiles();
  renderRow(inputRow("Screens and the log", ["screen-1.png", "screen-2.png", "build.log", "report.pdf", "diagram.svg"]
    .map((file, index) => ({ file, size: 1000 + index * 59_000 }))));
  const files = within(screen.getByRole("list", { name: "Files" }));
  expect(files.getAllByRole("listitem")).toHaveLength(5);
  const card = (name: string) => files.getByRole("button", { name });
  expect(card("Open screen-1.png")).toHaveTextContent("screen-1.pngPNG · 1,000 B");
  expect(card("Open build.log")).toHaveTextContent("build.logOpen · 116.2 KiB");
  // Only what opens and does not show itself has a second button.
  expect(files.getAllByRole("button").map(button => button.getAttribute("aria-label"))).toEqual(["Open screen-1.png",
    "Open screen-2.png", "Open build.log", "Download build.log", "Download report.pdf", "Download diagram.svg"]);
  expect(card("Download report.pdf")).toHaveTextContent("report.pdfPDF · 173.8 KiB");
  expect(card("Download diagram.svg")).toHaveTextContent("diagram.svgSVG · 231.4 KiB");
  // Without IntersectionObserver every image card is in view at once.
  await waitFor(() => expect(card("Open screen-2.png").querySelector("img")?.getAttribute("src")).toMatch(/^data:image\/png;base64,/));
  expect(card("Open build.log").querySelector("img")).toBeNull();
  expect(card("Download diagram.svg").querySelector("img")).toBeNull();

  fireEvent.click(card("Open screen-1.png"));
  expect(viewer().getByText("PNG · 1,000 B · 1 of 5")).toBeVisible();
  expect(viewer().getByRole("img", { name: "screen-1.png" }).getAttribute("src")).toMatch(/^data:image\/png;base64,/);
  expect(viewer().queryByRole("button", { name: "Previous file" })).toBeNull();
  fireEvent.click(viewer().getByRole("button", { name: "Next file" }));
  expect(viewer().getByText(/2 of 5$/)).toBeVisible();
  fireEvent.keyDown(window, { key: "ArrowRight" });
  const text = await viewer().findByLabelText("Contents of build.log");
  expect(text).toHaveTextContent("<b>not markup</b>");
  expect(text.querySelector("b")).toBeNull();
  fireEvent.keyDown(window, { key: "ArrowRight" });
  expect(viewer().getByText("No preview for this file type.")).toBeVisible();
  fireEvent.click(viewer().getAllByRole("button", { name: "Download report.pdf" }).at(-1)!);
  await waitFor(() => expect(saved).toEqual(["report.pdf"]));
  fireEvent.keyDown(window, { key: "ArrowRight" });
  expect(viewer().getByText("5 of 5", { exact: false })).toBeVisible();
  expect(viewer().queryByRole("img")).toBeNull();
  expect(viewer().queryByRole("button", { name: "Next file" })).toBeNull();
  fireEvent.keyDown(window, { key: "ArrowLeft" });
  expect(viewer().getByText(/4 of 5$/)).toBeVisible();
  fireEvent.click(viewer().getByRole("button", { name: "Close" }));
  await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());

  fireEvent.click(card("Download diagram.svg"));
  await waitFor(() => expect(saved).toEqual(["report.pdf", "diagram.svg"]));
  expect(screen.queryByRole("dialog")).toBeNull();
});

it("never shows SVG content as an image, even under a raster name", async () => {
  serveFiles();
  renderRow(inputRow("", [{ file: "disguised.png" }]));
  const card = screen.getByRole("button", { name: "Open disguised.png" });
  fireEvent.click(card);
  expect(await viewer().findByText("This file can’t be shown as an image.")).toBeVisible();
  expect(document.querySelectorAll("img")).toHaveLength(0);
  expect(document.querySelector("svg script, iframe, object, embed")).toBeNull();
});

it("keeps File unavailable for a removed file and offers Retry after a failed load", async () => {
  let flaky = true;
  const { requests } = serveFiles(name => name === "screen-1.png"
    ? new APIError({ status: 404, body: {}, message: "not found" })
    : name === "build.log" && flaky ? new Error("network") : undefined);
  renderRow(inputRow("", [{ file: "screen-1.png", size: 10 }, { file: "build.log", size: 20 }]));
  const files = within(screen.getByRole("list", { name: "Files" }));
  await waitFor(() => expect(files.getByText(/^File unavailable/)).toHaveTextContent("File unavailable · 10 B"));
  expect(files.queryByRole("button", { name: "Open screen-1.png" })).toBeNull();

  fireEvent.click(files.getByRole("button", { name: "Open build.log" }));
  expect(await viewer().findByText("Couldn’t load this file.")).toBeVisible();
  flaky = false;
  fireEvent.click(viewer().getByRole("button", { name: "Retry" }));
  expect(await viewer().findByLabelText("Contents of build.log")).toHaveTextContent("step 1 ok");
  expect(requests.filter(name => name === "build.log")).toHaveLength(2);
  fireEvent.keyDown(screen.getByRole("dialog"), { key: "Escape" });
  await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
});

it("says when a long text file is cut to its first 1 MiB and sizes files from their bytes", async () => {
  contents["huge.log"] = "x".repeat(1024 * 1024) + "the rest";
  serveFiles();
  renderRow(inputRow("", [{ file: "screen-1.png" }, { file: "huge.log" }, { file: "build.log" }]));
  const files = within(screen.getByRole("list", { name: "Files" }));
  expect(files.getByRole("button", { name: "Open huge.log" })).toHaveTextContent(/^huge\.logOpen$/);
  await waitFor(() => expect(files.getByRole("button", { name: "Open screen-1.png" })).toHaveTextContent("PNG · 16 B"));

  fireEvent.click(files.getByRole("button", { name: "Open huge.log" }));
  const text = await viewer().findByLabelText("Contents of huge.log");
  expect(text.textContent).toBe("x".repeat(1024 * 1024));
  expect(viewer().getByText("Only the first 1 MiB is shown. Download has the full file.")).toBeVisible();
  expect(viewer().getByText("LOG · 1 MiB · 2 of 3")).toBeVisible();
  fireEvent.keyDown(window, { key: "ArrowRight" });
  expect(await viewer().findByLabelText("Contents of build.log")).toHaveTextContent("step 1 ok");
  expect(viewer().queryByText(/Only the first/)).toBeNull();
});

it("shows the files of the latest edit", () => {
  serveFiles();
  const message = { conversation_id: "pair", at: peer.at, data: { message_id: "stored", to: "primary" } };
  const [row] = projectFeed([
    { ...message, seq: 1, type: "user.input", data: { ...message.data, text: "First", attachments: [{ file: "build.log" }] } },
    { ...message, seq: 2, type: "message.edited", data: { ...message.data, revision: 2, text: "Edited",
      attachments: [{ file: "screen-1.png" }, { file: "1234567812344abc8def123456789abc-report.pdf", name: "report.pdf" }] } },
  ]);
  renderRow(row);
  const files = within(screen.getByRole("list", { name: "Files" }));
  expect(files.getAllByRole("button").map(button => button.getAttribute("aria-label")))
    .toEqual(["Open screen-1.png", "Download report.pdf"]);
});

it("does not fetch a file that is still uploading when the viewer steps to it", async () => {
  const { requests } = serveFiles();
  renderRow(inputRow("", [{ file: "screen-1.png", state: "uploaded" }, { file: "build.log", state: "uploading" }]));
  const files = within(screen.getByRole("list", { name: "Files" }));
  expect(files.getByText("build.log").closest(".ui-attachment")).toHaveTextContent("Uploading…");
  expect(files.queryByRole("button", { name: "Open build.log" })).toBeNull();
  fireEvent.click(files.getByRole("button", { name: "Open screen-1.png" }));
  fireEvent.click(viewer().getByRole("button", { name: "Next file" }));
  expect(viewer().getByText("This file is still uploading.")).toBeVisible();
  expect(viewer().queryByRole("button", { name: /^Download/ })).toBeNull();
  expect(requests).not.toContain("build.log");
});

it("says Uploading… only while a file uploads, and Not uploaded for a waiting or failed one", () => {
  const { requests } = serveFiles();
  renderRow(inputRow("", [{ file: "screen-1.png", state: "uploaded" }, { file: "build.log", state: "failed" },
    { file: "report.pdf", state: "waiting" }, { file: "screen-2.png", state: "uploading" }]));
  const files = within(screen.getByRole("list", { name: "Files" }));
  const meta = (name: string) => files.getByText(name).closest(".ui-attachment")!.querySelector(".ui-attachment-meta");
  expect(meta("build.log")).toHaveTextContent(/^Not uploaded$/);
  expect(meta("report.pdf")).toHaveTextContent(/^Not uploaded$/);
  expect(meta("screen-2.png")).toHaveTextContent(/^Uploading…$/);
  fireEvent.click(files.getByRole("button", { name: "Open screen-1.png" }));
  fireEvent.click(viewer().getByRole("button", { name: "Next file" }));
  expect(viewer().getByText("Not uploaded", { selector: "p" })).toBeVisible();
  expect(viewer().queryByText("This file is still uploading.")).toBeNull();
  expect(requests).not.toContain("build.log");
});

const emptyQuestions: Questions = { available: true, failed: false, missed: [], waiting: [], dismiss: vi.fn(), reload: vi.fn(), answer: vi.fn(), undo: vi.fn(), show: vi.fn(),
  away: new Set(), errors: new Map(), drafts: createDrafts(), deletesBranch: () => false, turnBranch: vi.fn() };
const room = { conversation_id: "pair", at: peer.at, role: "primary", agent: "claude" } as const;
const asked: HistoryEvent = { ...room, seq: 1, type: "user.question", data: {
  question_id: 17, phase: "asked", question: "Which limit?", context: "None now.", problem: "Pick one.",
  options: [{ label: "Refuse", pros: "Clear.", cons: "Breaks.", effort_hours: 6 }, { label: "Slow", pros: "Soft.", cons: "Hidden.", effort_hours: 0 }],
  recommended: 1, reason: "It is clear.", blocks_task: true,
} };

it("leads from an open question to its card and shows the decision afterwards", () => {
  const closed: HistoryEvent = { ...room, seq: 2, type: "user.question",
    data: { question_id: 17, phase: "answered", question: "Which limit?", choice: 2, choice_label: "Slow", message_id: "m" } };
  const show = vi.fn();
  const state = (value: Partial<Questions>) => ({ wrapper: ({ children }: { children: ReactNode }) =>
    <QuestionsContext.Provider value={{ ...emptyQuestions, show, ...value }}>{children}</QuestionsContext.Provider> });
  const open = projectFeed([asked])[0];
  renderRow(open, false, state({}));
  const card = () => within(screen.getByRole("article", { name: "Claude Code event" }));
  expect(card().getByText("Which limit?")).toBeVisible();
  // The form itself is only on the Questions page.
  expect(card().queryByText("Pick one.")).toBeNull();
  fireEvent.click(card().getByRole("button", { name: "Answer" }));
  expect(show).toHaveBeenCalledWith(17);
  cleanup();
  renderRow(open, false, state({ away: new Set(["pair:17"]) }));
  expect(card().getByText("Sending your answer…")).toBeVisible();
  expect(card().queryByRole("button", { name: "Answer" })).toBeNull();
  cleanup();
  renderRow(open, false, state({ errors: new Map([["pair:17", { message: "x", unconfirmed: true }]]) }));
  expect(card().getByText("Your answer may not have been sent")).toBeVisible();
  cleanup();
  renderRow(open, false, state({ errors: new Map([["pair:17", { message: "x", unconfirmed: false }]]) }));
  expect(card().getByText("Your answer was not sent")).toBeVisible();
  cleanup();
  renderRow(projectFeed([asked, closed])[0], false, state({}));
  expect(card().getByText("2. Slow")).toBeVisible();
  expect(card().queryByRole("button", { name: "Answer" })).toBeNull();
});

it("does not show a withdrawn question as a decision", () => {
  renderRow(projectFeed([asked, { ...room, seq: 2, type: "user.question",
    data: { question_id: 17, phase: "withdrawn", question: "Which limit?", close_reason: "Not needed" } }])[0]);
  expect(screen.getByText("Closed by the agent: Not needed")).not.toHaveClass("question-decision");
});

it("names the answer of the Questions page in the byline only", () => {
  renderRow(projectFeed([{ conversation_id: "pair", seq: 3, at: peer.at, type: "user.input", data: {
    message_id: "m", to: "primary", question_id: 17, text: "Answer from the Questions page:\n#17 Which limit? → 2. Slow",
  } }])[0]);
  const row = within(screen.getByRole("article", { name: "Your answer from Questions event" }));
  expect(row.getByText("#17")).toBeVisible();
  expect(row.queryByText(/Answer from the Questions page/)).toBeNull();
});

it.each([
  ["https://gitlab.example/mr/12", "Merge request", "Pipeline failed"],
  ["https://github.com/team/api/pull/68", "Pull request", "Checks failed"],
])("names failed checks in the history of %s", (merge_url, title, failure) => {
  renderRow(projectFeed([{ ...room, seq: 1, type: "user.question", data: { question_id: 18, phase: "failed", question: "Retry once", merge_url } }])[0]);
  expect(screen.getByText(title)).toBeVisible();
  expect(screen.getByText(failure, { exact: false })).toBeVisible();
});

it("follows a merge request from its checks to the decision", () => {
  const phase = (seq: number, phase: string, more = {}): HistoryEvent => ({ ...room, seq, type: "user.question",
    data: { question_id: 18, phase, question: seq === 1 ? "!12 in team/api" : "!12 Retry once", merge_url: "https://gitlab.example/mr/12", ...more } });
  const show = vi.fn();
  const row = (events: HistoryEvent[], value: Partial<Questions> = {}) => {
    cleanup();
    renderRow(projectFeed(events)[0], false, { wrapper: ({ children }: { children: ReactNode }) =>
      <QuestionsContext.Provider value={{ ...emptyQuestions, show, ...value }}>{children}</QuestionsContext.Provider> });
    return within(screen.getByRole("article", { name: "Claude Code event" }));
  };
  const checks = phase(1, "checks"), open = phase(2, "open");
  expect(row([checks]).getByText("Checks are running")).toBeVisible();
  expect(screen.queryByRole("button", { name: "Decide" })).toBeNull();
  const card = row([checks, open]);
  expect(card.getByText("Ready to merge")).toBeVisible();
  expect(card.getByRole("link", { name: "!12 Retry once" })).toHaveAttribute("href", "https://gitlab.example/mr/12");
  fireEvent.click(card.getByRole("button", { name: "Decide" }));
  expect(show).toHaveBeenCalledWith(18);
  expect(row([checks, open], { away: new Set(["pair:18"]) }).getByText("Sending your decision…")).toBeVisible();
  const undo = vi.fn();
  const decision = { key: "pair:18", title: "!12 Retry once", actionId: "a", status: "Waiting for GitLab", undo };
  const waiting = row([checks, open], { away: new Set(["pair:18"]), waiting: [decision] });
  expect(waiting.getByText("Waiting for GitLab")).toBeVisible();
  expect(waiting.queryByText("Sending your decision…")).toBeNull();
  expect(waiting.queryByRole("button", { name: "Decide" })).toBeNull();
  fireEvent.click(waiting.getByRole("button", { name: "Undo" }));
  expect(undo).toHaveBeenCalledOnce();
  const failed = row([checks, open], { away: new Set(["pair:18"]), waiting: [{ ...decision, undoFailed: true }] });
  expect(failed.getByRole("alert")).toHaveTextContent("Couldn’t confirm Undo. Try again.");
  expect(failed.getByRole("button", { name: "Undo" })).toBeEnabled();
  const undoProblem = "Too late to undo. The decision was already sent.";
  const sent = row([checks, open], { away: new Set(["pair:18"]), lateUndoKey: decision.key, undoProblem });
  expect(sent.getByRole("alert")).toHaveTextContent(undoProblem);
  expect(sent.queryByRole("button", { name: "Undo" })).toBeNull();
  const merged = row([checks, open, phase(3, "merged", { answer: "Thanks!" })]);
  expect(merged.getByText(/^Merged/)).toBeVisible();
  expect(merged.getByText("Thanks!")).toBeVisible();
  expect(screen.queryByRole("button", { name: "Decide" })).toBeNull();
});

it("does not show a message of Pandbox about a merge request as the user's", () => {
  renderRow(projectFeed([{ conversation_id: "pair", seq: 3, at: peer.at, type: "user.input", data: {
    message_id: "m", to: "primary", question_id: 18, from_web: false, text: "Update from Pandbox, not from the user:\n#18 MR !7 → merged into main on GitLab.",
  } }])[0]);
  const row = within(screen.getByRole("article", { name: "Pandbox event" }));
  expect(row.getByText("#18")).toBeVisible();
  expect(row.queryByText(/not from the user/)).toBeNull();
});

const instructions = "You are the primary agent.\n- Rule <one> with **stars**\n";
const processStart = (generation: number, role: "primary" | "peer" = "primary"): HistoryEvent => ({ conversation_id: "pair", seq: 4, at: peer.at,
  type: "agent.process", role, agent: "codex", generation, data: { reason: "started_for_input", instructions } });

it("shows the instructions of a first start as one folded item from Pandbox", () => {
  const [post] = projectFeed([processStart(1)]);
  renderRow(post, true);
  const row = screen.getByRole("article", { name: "Pandbox event" });
  expect(row.querySelector("img")).toBeNull();
  expect(row.querySelector(".history-avatar")).toHaveTextContent("P");
  expect(within(row).getByText("Instructions for Codex (Primary)")).toBeVisible();
  expect(row.querySelector("details")).not.toHaveAttribute("open");
  expect(within(row).queryByText(/You are the primary agent/)).toBeNull();
  expect(within(row).queryByText(/Agent restarted/)).toBeNull();

  cleanup();
  renderRow(post, false, {}, [`${post.key}/instructions`]);
  expect(screen.getByText("Instructions for Codex")).toBeVisible();
  const text = screen.getByText(/You are the primary agent/);
  expect(text.tagName).toBe("PRE");
  expect(text).toHaveClass("history-full-text");
  expect(text.textContent).toBe(instructions);

  cleanup();
  renderRow(projectFeed([processStart(1, "peer")])[0], true);
  expect(screen.getByText("Instructions for Codex (Peer)")).toBeVisible();
});

it("adds new instructions to the restart of the agent", () => {
  const [post] = projectFeed([processStart(2)]);
  renderRow(post);
  const row = within(screen.getByRole("article", { name: "Codex event" }));
  expect(row.getByText("Agent restarted")).toBeVisible();
  expect(row.getByText("New instructions")).toBeVisible();
  cleanup();
  renderRow({ ...post, instructions: undefined });
  expect(screen.getByText("Agent restarted")).toBeVisible();
  expect(screen.queryByText("New instructions")).toBeNull();
});

it.each([
  [{}, true, null],
  [{ instructions_follow: true, asks_questions: true }, true,
    "“Ask you questions” is on. Each agent gets its instructions with its first message, and they appear here."],
  [{ instructions_follow: true }, true, "Each agent gets its instructions with its first message, and they appear here."],
  [{ instructions_follow: true }, false, "The agent gets its instructions with its first message, and they appear here."],
])("tells in the ready row what the agents will get: %j, pair %s", (more, pair, hint) => {
  renderRow(projectFeed([{ conversation_id: "pair", seq: 1, at: peer.at, type: "conversation.status",
    data: { status: "active", reason: "sandbox_ready", ...more } }])[0], pair);
  const row = screen.getByRole("article", { name: "Pandbox event" });
  expect(within(row).getByText("Ready.")).toBeVisible();
  expect(row.querySelector(".history-hint")?.textContent ?? null).toBe(hint);
});

it.each([["on", "Messenger is on now."], ["off", "Messenger is off now."]])("shows what a resumed Codex was told about the messenger: %s", (state, title) => {
  const text = `The messenger between sandboxes is ${state} now.\n- **Exactly** as sent\n`;
  const [post] = projectFeed([{ conversation_id: "pair", seq: 5, at: peer.at, type: "agent.messenger", role: "primary", agent: "codex", generation: 2,
    data: { state, text } }]);
  renderRow(post);
  const row = screen.getByRole("article", { name: "Pandbox event" });
  expect(row.querySelector("img")).toBeNull();
  expect(within(row).getByText(title)).toBeVisible();
  expect(within(row).getByText("What Codex was told")).toBeVisible();
  expect(row.querySelector("pre")).toBeNull();
  expect(filterFeed([post], new Set(["system"]))).toEqual([]);
  cleanup();
  renderRow(post, false, {}, [`${post.key}/told`]);
  expect(document.querySelector("pre")?.textContent).toBe(text);
});

it.each([[true, "both agents"], [false, "the agent"]])("folds the environment guide into the ready row: pair %s", (pair, whose) => {
  const guide = "You are working in a Pandbox workspace.\nAvailable commands: git, *node*.";
  const ready = (more = {}) => projectFeed([{ conversation_id: "pair", seq: 1, at: peer.at, type: "conversation.status",
    data: { status: "active", reason: "sandbox_ready", ...more } }])[0];
  renderRow(ready(), pair);
  expect(screen.queryByText("Environment guide")).toBeNull();
  cleanup();
  const post = ready({ environment_guide: guide });
  renderRow(post, pair);
  expect(screen.getByText("Environment guide")).toBeVisible();
  expect(document.querySelector("pre")).toBeNull();
  cleanup();
  renderRow(post, pair, {}, [`${post.key}/environment`]);
  expect(screen.getByText(`Prepared by Pandbox for the instruction files of ${whose}.`)).toBeVisible();
  expect(document.querySelector("pre")?.textContent).toBe(guide);
});

const expected: Record<string, string> = {
  choice: "Slow the answers down",
  "choice-comment": "Slow the answers down | Start with new clients.",
  yes: "Yes",
  "no-comment": "No | Not this week.",
  own: "Ask the clients first.",
  "own-yes-no": "Only for admins.",
  "merge-delete": "Merged MR 4 | into main, branch to be deleted | Thanks!",
  "merge-keep": "Merged MR 4 | into main, branch kept",
  close: "Closed MR 4 | Not needed.",
  return: "Returned MR 4 | Check the tests.",
  "return-earlier-commit": "Returned MR 4 | Check the tests.",
  merged: "MR 4 · Merged on GitLab",
  "merged-github": "PR 4 · Merged on GitHub",
  closed: "MR 4 · Closed on GitLab",
  "pipeline-success": "MR 4 · Pipeline of main passed · 1 optional job failed",
  "pipeline-failed": "MR 4 · Pipeline of main failed · deploy:v1",
  "no-pipeline": "MR 4 · No pipeline of main",
  "failed-many": "MR 4 · Pipeline failed · no longer waits for you",
  "failed-github": "PR 4 · Checks failed · no longer waits for you",
  canceled: "MR 4 · Pipeline canceled · no longer waits for you",
  draft: "MR 4 · It is a draft · no longer waits for you",
  "stopped-token-cannot-read": "PR 4 · Pandbox stopped watching it",
  "stopped-not-connected": "MR 4 · Pandbox stopped watching it",
  "stopped-not-found": "MR 4 · Pandbox stopped watching it",
  "stopped-read-failed": "MR 4 · Pandbox stopped watching it",
  "stopped-decision-unknown": "MR 4 · Pandbox stopped watching it · the result of your decision is unknown",
};

it.each(answers.items)("renders the server sample $id from its fields", ({ data, visibility }) => {
  const owner = visibility.all_of.includes("input");
  const { card, decision, update, question_number, text, id } = data;
  renderRow(projectFeed([{ ...room, seq: 1, type: "user.input", data: {
    question_id: question_number, message_id: id, text, card, decision, update, from_web: owner,
  } }])[0]);
  const row = screen.getByRole("article", { name: owner ? "Your answer event" : "Pandbox event" });
  expect(row).toHaveAttribute("data-kind", owner ? "owner" : "notice");
  expect(row.querySelector(".answer-question")?.textContent).toBe(owner ? `#1${card.text}` : undefined);
  expect(row.querySelector("button.answer-question, button.answer-update")).toBeNull();
  const lines = row.querySelectorAll(".answer-decision > span:last-child, .answer-detail, .answer-cell .ui-markdown, .answer-update");
  expect(Array.from(lines, line => line.textContent).join(" | ")).toBe(expected[id]);
  expect(row.textContent).not.toContain(text);
  expect(within(row).getByRole("button", { name: "Show original" })).toBeInTheDocument();
});

const request = { kind: "merge_request", reference: 12, host: "github" };
const pipeline = { type: "pipeline", target_branch: "main" };
it.each([
  [{ status: "failed", failed_jobs: ["unit"], failed_jobs_count: 1, failed_jobs_more: true }, "failed · unit, possibly others"],
  [{ status: "failed", failed_jobs: ["unit"], failed_jobs_count: 3 }, "failed · unit +2"],
  [{ status: "failed", failed_jobs: ["unit"], failed_jobs_count: 10, failed_jobs_more: true }, "failed · unit +9 or more"],
  [{ status: "success", optional_failed_count: 3, failed_jobs_more: true }, "passed · 3 or more optional jobs failed"],
  [{ status: "manual" }, "finished with manual jobs left"],
  [{ status: "skipped" }, "skipped"],
  [{ status: "canceled" }, "canceled"],
] as const)("describes checks without guessing missing jobs: %s", (fields, suffix) => {
  renderRow(projectFeed([{ ...room, seq: 1, type: "user.input", data: {
    question_id: 7, from_web: false, card: request, update: { ...pipeline, ...fields }, text: "Original",
  } }])[0]);
  const row = screen.getByRole("article", { name: "Pandbox event" });
  expect(row.querySelector(".answer-update")?.textContent).toBe(`PR 12 · Checks of main ${suffix}`);
});

it.each([
  { card: request }, { decision: { type: "yes" } }, { card: request, decision: { type: "unknown" } },
  { card: request, update: { type: "unknown" } }, { card: request, update: { type: "merged" }, decision: { type: "close" } },
])("keeps the ordinary message for incomplete or unsupported fields: %s", fields => {
  renderRow(projectFeed([{ ...room, seq: 1, type: "user.input", data: { question_id: 7, text: "Ordinary message", ...fields } }])[0]);
  expect(screen.getByText("Ordinary message")).toBeVisible();
  expect(screen.queryByText("Show original")).toBeNull();
});

it("links an answer only after Questions lists its card in Answered", () => {
  const show = vi.fn();
  const row = projectFeed([{ ...room, conversation_id: limit.conversation_id, seq: 1, type: "user.input", data: {
    question_id: limit.number, from_web: true, text: "Original", card: { kind: "question", text: limit.question }, decision: { type: "yes" },
  } }])[0];
  let list: Questions["list"] = { open: [limit], closed: [], pending: [] };
  const rerender = renderRow(row, false, { wrapper: ({ children }) =>
    <QuestionsContext.Provider value={{ ...emptyQuestions, list, show }}>{children}</QuestionsContext.Provider> });
  const name = /^#17/;
  expect(screen.queryByRole("button", { name })).toBeNull();
  list = { open: [], closed: [closedOf(limit, { state: "answered" })], pending: [] };
  rerender(row);
  fireEvent.click(screen.getByRole("button", { name }));
  expect(show).toHaveBeenCalledWith(limit.number);
});
