import { expect, it } from "vitest";
import { backendNotSupported, composition, unavailableText } from "./components";
import type { Component } from "../../api";

it("names both agents in a profile summary without the server catalog", () => {
  expect(composition({
    tools: [{ id: "codex", selector: { kind: "latest" } }, { id: "claude", selector: { kind: "latest" } }],
    services: [{ id: "postgres", selector: { kind: "latest" } }],
  })).toBe("Codex · Claude Code · PostgreSQL");
});

it("says in words why a catalog row cannot be added", () => {
  const row = (kind: Component["kind"], short: string, name: string, unavailable_reason = backendNotSupported): Component =>
    ({ kind, short, name, description: "", purpose: "", symbol: "", unavailable_reason });
  const cases: [Component, string[], string][] = [
    [row("tools", "postgres", "psql"), [], "Not available: Pandbox cannot install psql yet. For a database, search for PostgreSQL and add the service."],
    [row("tools", "redis", "redis"), [], "Not available: Pandbox cannot install redis yet. For a database, search for Redis and add the service."],
    [row("tools", "mongodb", "mongodb"), [], "Not available: Pandbox cannot install mongodb yet. For a database, search for MongoDB and add the service."],
    [row("tools", "postgres", "psql"), ["tools:codex", "services:postgres"], "Not available: Pandbox cannot install psql yet. This profile already has the PostgreSQL service."],
    [row("tools", "mongodb", "mongodb"), ["services:mongo"], "Not available: Pandbox cannot install mongodb yet. This profile already has the MongoDB service."],
    [row("tools", "ffmpeg", "ffmpeg"), ["services:postgres"], "Not available: Pandbox cannot install this tool yet."],
    [row("tools", "postgres", "psql", "a_future_reason"), [], "Not available: Pandbox cannot install this component."],
    [row("services", "postgres", "PostgreSQL"), [], "Not available: Pandbox cannot install this component."],
    [row("browser", "playwright-chromium", "Chromium + Playwright"), [], "Not available: Pandbox cannot install this component."],
  ];
  for (const [item, added, text] of cases) {
    expect(unavailableText(item, added)).toBe(text);
    expect(text).not.toMatch(/backend_not_supported|a_future_reason|platform/);
  }
});
