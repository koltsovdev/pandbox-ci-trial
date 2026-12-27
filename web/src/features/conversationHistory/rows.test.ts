import { expect, it } from "vitest";
import { feedAgentLabel } from "./rows";

it("names the role only when both agents of a pair are the same", () => {
  const same = new Map([["primary", "Codex"], ["peer", "Codex"]]);
  expect(feedAgentLabel("primary", true, "Codex", same)).toBe("Codex (Primary)");
  expect(feedAgentLabel("peer", true, "Codex", same)).toBe("Codex (Peer)");
  const different = new Map([["primary", "Claude Code"], ["peer", "Codex"]]);
  expect(feedAgentLabel("primary", true, "Claude Code", different)).toBe("Claude Code");
  expect(feedAgentLabel("peer", true, "Codex", different)).toBe("Codex");
  expect(feedAgentLabel("primary", false, "Codex", new Map([["primary", "Codex"]]))).toBe("Codex");
});

it("names an agent of a pair by its role until the agent is known", () => {
  const unknown = new Map<string, string>();
  expect(feedAgentLabel("primary", true, undefined, unknown)).toBe("Primary agent");
  expect(feedAgentLabel("peer", true, undefined, unknown)).toBe("Peer agent");
  expect(feedAgentLabel("primary", false, undefined, unknown)).toBe("Agent");
});
