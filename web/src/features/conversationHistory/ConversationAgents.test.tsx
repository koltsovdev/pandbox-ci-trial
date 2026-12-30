// @vitest-environment jsdom
import "@testing-library/jest-dom/vitest";
import { MantineProvider } from "@mantine/core";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import type { Session } from "../../api";
import { compactNumber } from "../../ui/formatNumber";
import { ConversationAgents } from "./ConversationAgents";
import type { AgentContext, ConversationParticipant } from "./types";

afterEach(cleanup);
vi.stubGlobal("matchMedia", () => ({ matches: false, addEventListener: vi.fn(), removeEventListener: vi.fn() }));

const participant = (role: "primary" | "peer", kind: "codex" | "claude", model: string, effort: string, context?: AgentContext): ConversationParticipant =>
  ({ role, generation: 1, agent: { kind, model, effort }, context });
const primary = participant("primary", "codex", "GPT-6.2 Sol", "High", { used: 65_600, window: 200_000 });
const peer = participant("peer", "claude", "Opus 5.6", "High", { used: 41_800, window: 200_000 });

function show(participants?: ConversationParticipant[], selection?: Session["agent_selection"]) {
  render(<MantineProvider env="test"><ConversationAgents participants={participants} selection={selection} catalog={{}} /></MantineProvider>);
  const header = screen.getByLabelText("Agents");
  return { header, lines: [...header.querySelectorAll(".headless-agent-line")].map(line => line.textContent) };
}

// Role queries walk the whole Mantine page and take seconds on a busy machine.
function openDetails() {
  const dialog = document.querySelector<HTMLElement>("[role=dialog]");
  expect(dialog).not.toBeNull();
  return dialog!;
}

async function details() {
  fireEvent.click(screen.getByLabelText("Agent details"));
  return [...(await waitFor(openDetails)).children].map(row => [...row.children].map(part => part.textContent));
}

it("names both agents of a pair with their roles and separate meters", async () => {
  const { header, lines } = show([primary, peer]);
  expect(lines).toEqual(["PrimaryGPT-6.2 Sol· High66k / 200k", "PeerOpus 5.6· High42k / 200k"]);
  const meters = [...header.querySelectorAll("progress")];
  expect(meters.map(meter => meter.getAttribute("aria-label"))).toEqual(["Primary context window", "Peer context window"]);
  expect(meters[0]).toHaveAttribute("aria-valuetext", "65,600 of 200,000 tokens, 32%");
  expect(await details()).toEqual([
    ["Primary · Codex · GPT-6.2 Sol · High", "65,600 / 200,000 tokens"],
    ["Peer · Claude Code · Opus 5.6 · High", "41,800 / 200,000 tokens"],
  ]);
});

it("tells apart a pair on the same model", () => {
  const same = { ...primary, agent: { kind: "claude" as const, model: "Opus 5.6", effort: "Medium" } };
  expect(show([same, peer]).lines).toEqual(["PrimaryOpus 5.6· Medium66k / 200k", "PeerOpus 5.6· High42k / 200k"]);
});

it("gives a single agent no role", async () => {
  expect(show([primary]).lines).toEqual(["GPT-6.2 Sol· High66k / 200k"]);
  expect(await details()).toEqual([["Codex · GPT-6.2 Sol · High", "65,600 / 200,000 tokens"]]);
});

it("shows no number and no meter before the first measurement", async () => {
  const { header, lines } = show([{ ...primary, context: undefined }]);
  expect(lines).toEqual(["GPT-6.2 Sol· High"]);
  expect(header.querySelector("progress")).toBeNull();
  expect(await details()).toEqual([["Codex · GPT-6.2 Sol · High", "Context unknown"]]);
});

it("shows the used tokens alone when the limit is unknown", async () => {
  const { header, lines } = show([{ ...primary, context: { used: 65_600 } }]);
  expect(lines).toEqual(["GPT-6.2 Sol· High66k"]);
  expect(header.querySelector("progress")).toBeNull();
  expect(await details()).toEqual([["Codex · GPT-6.2 Sol · High", "65,600 tokens"]]);
});

it("says when the meter counts to the compaction threshold", async () => {
  const { header } = show([{ ...primary, context: { used: 65_600, window: 200_000, threshold: 160_000, percentage_base: "threshold" } }]);
  expect(header.querySelector("progress")).toHaveAccessibleName("Primary compaction threshold");
  expect(await details()).toEqual([["Codex · GPT-6.2 Sol · High", "65,600 / 160,000 tokens of compaction threshold"]]);
});

it("shows what the current run uses", () => {
  const selection = { generation: 1, execution_id: "run", kind: "codex", model: "GPT-6 Astra", effort: "Ultra" };
  expect(show([{ ...primary, context: undefined, execution_id: "run", selection } as ConversationParticipant]).lines).toEqual(["GPT-6 Astra· Ultra"]);
});

it("falls back to the selection of the sandbox until the conversation is read", async () => {
  const { header, lines } = show(undefined, { kind: "claude", model: "Opus 5.6", effort: "High" });
  expect(lines).toEqual(["Opus 5.6· High"]);
  expect(header.querySelector("progress")).toBeNull();
  expect(await details()).toEqual([["Claude Code · Opus 5.6 · High"]]);
});

it("says when no model is known", () => {
  expect(show().lines).toEqual(["Model unavailable"]);
});

it("closes the details with Escape and returns focus to the row", async () => {
  show([primary, peer]);
  const button = screen.getByLabelText("Agent details");
  button.focus();
  await details();
  await waitFor(() => expect(openDetails()).toHaveFocus());
  fireEvent.keyDown(document.activeElement!, { key: "Escape" });
  await waitFor(() => expect(document.querySelector("[role=dialog]")).toBeNull());
  await waitFor(() => expect(button).toHaveFocus());
});

it.each([[950, "950"], [65_600, "66k"], [999_499, "999k"], [999_500, "1M"], [1_234_000, "1.2M"]])("shortens %i to %s", (value, short) => {
  expect(compactNumber(value)).toBe(short);
});
