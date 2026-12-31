import { expect, it } from "vitest";
import { feedAgentLabel, historySource } from "./rows";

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

it.each([
  [{ text: "Go on" }, "input"],
  [{ text: "Go on", from_web: false }, "input"],
  [{ text: "Answer", question_id: 17 }, "input"],
  [{ text: "Answer", question_id: 17, from_web: true }, "input"],
  [{ text: "Update", question_id: 18, from_web: false }, "system"],
])("counts what Pandbox writes about a merge request as a system notice: %j", (data, source) => {
  for (const type of ["user.input", "message.edited"]) {
    expect(historySource({ conversation_id: "room", seq: 1, at: "2026-12-26T10:00:00Z", type, data })).toBe(source);
  }
});

it("counts a shared file as output of the agent that sent it", () => {
  const file = { conversation_id: "room", seq: 1, at: "2026-12-26T10:00:00Z", type: "agent.file.export", data: { name: "report.pdf" } };
  expect(historySource({ ...file, role: "primary" })).toBe("primary");
  expect(historySource({ ...file, role: "peer" })).toBe("peer");
  expect(historySource(file)).toBeUndefined();
});
