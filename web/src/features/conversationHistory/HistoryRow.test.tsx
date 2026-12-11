// @vitest-environment jsdom
import "@testing-library/jest-dom/vitest";
import { MantineProvider } from "@mantine/core";
import { cleanup, fireEvent, render, screen, within } from "@testing-library/react";
import { createRef } from "react";
import { afterEach, expect, it, vi } from "vitest";
import { HistoryRowContent, type Expansion } from "./HistoryRow";
import { filterFeed, projectFeed, type FeedPost } from "./projectFeed";
import type { HistoryEvent } from "./types";

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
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

function renderRow(row: FeedPost, pair = false) {
  vi.stubGlobal("matchMedia", () => ({ matches: false, addEventListener: vi.fn(), removeEventListener: vi.fn() }));
  const expansion: Expansion = { expandedSections: new Set(), setOpen: vi.fn(), setExpandedCard: vi.fn() };
  const viewport = createRef<HTMLDivElement>();
  const content = (row: FeedPost) => <MantineProvider env="test">
    <div ref={viewport}><HistoryRowContent row={row} sandbox="pair" active pair={pair} expansion={expansion}
      agents={new Map()} viewport={viewport} /></div>
  </MantineProvider>;
  const { rerender } = render(content(row));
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

const attachments = [{ file: "verification.txt" }, { file: "preview.png" }];
const attachmentBlock = "\n\n[Attached files — read them to see the content]\n" +
  "- /workspace/attachments/verification.txt\n- /workspace/attachments/preview.png\n";

function inputRow(text: string, files = attachments) {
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
  expect(row.getByRole("button", { name: "Download verification.txt" })).toBeVisible();
  expect(row.getByRole("button", { name: "Download preview.png" })).toBeVisible();
  expect(row.getAllByRole("button", { name: /^Download / })).toHaveLength(2);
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
