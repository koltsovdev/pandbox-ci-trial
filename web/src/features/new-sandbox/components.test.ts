import { expect, it } from "vitest";
import { composition } from "./components";

it("names both agents in a profile summary without the server catalog", () => {
  expect(composition({
    tools: [{ id: "codex", selector: { kind: "latest" } }, { id: "claude", selector: { kind: "latest" } }],
    services: [{ id: "postgres", selector: { kind: "latest" } }],
  })).toBe("Codex · Claude Code · PostgreSQL");
});
