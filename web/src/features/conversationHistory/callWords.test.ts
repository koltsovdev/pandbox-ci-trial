import { expect, it } from "vitest";
import { callWords, commandLine } from "./callWords";
import type { HistoryEvent } from "./types";

const call = (data: HistoryEvent["data"]) => callWords({ key: "call", updates: [],
  event: { conversation_id: "room", seq: 1, type: "agent.tool", at: "2026-10-25T00:30:00Z", data: { phase: "started", ...data } } });

it.each([
  ["what the agent wrote", { name: "Bash", input: "tail -n 200 bot.log", description: "Check the bot log" }, { text: "Check the bot log" }],
  ["the file a command reads", { name: "shell", input: "/bin/bash -lc 'cat config.go'", action: { kind: "read", name: "config.go" } }, { text: "Read config.go" }],
  ["the command", { name: "Bash", input: "make build" }, { text: "make build", code: true }],
  ["a command in arguments", { name: "Bash", input: '{"command":"make build"}' }, { text: "make build", code: true }],
  ["a read file", { name: "Read", input: "/workspace/repo/config.go" }, { text: "Read config.go" }],
  ["an edited file", { name: "Edit", input: "/workspace/repo/retry.go" }, { text: "Edit retry.go" }],
  ["changed files", { name: "file_change", input: "/workspace/a/one.go, /workspace/b/two.go" }, { text: "Edit one.go, two.go" }],
  ["a search", { name: "Grep", input: "retryAfter" }, { text: "Search “retryAfter”" }],
  ["a search in arguments", { name: "Grep", input: '{"pattern":"retryAfter","path":"internal"}' }, { text: "Search “retryAfter”" }],
  ["another tool", { name: "pandbox.list_sandboxes", input: "{}" }, { text: "pandbox.list_sandboxes" }],
  ["a call without input", { name: "Bash" }, { text: "Bash" }],
  ["an unknown action", { name: "shell", input: "ls", action: { kind: "list", name: "src" } }, { text: "ls", code: true }],
])("names a call by %s", (_, data, words) => {
  expect(call(data)).toEqual(words);
});

it.each([
  ["/bin/bash -lc 'git diff --stat'", "git diff --stat"],
  ["/opt/pandbox/runtime/bin/bash -lc 'sleep 12; echo background-finished'", "sleep 12; echo background-finished"],
  ["bash -lc ls", "ls"],
  [`/bin/bash -lc "cd /workspace/repo && go test ./..."`, "go test ./..."],
  ["/bin/zsh -lc 'printf '\\''%s'\\'' done'", "printf '%s' done"],
  ["/bin/bash -lc 'cat <<EOF > long.txt", "cat <<EOF > long.txt"],
  ["cd /workspace/repo; tail bot.log", "tail bot.log"],
  ["cd \"my folder\" && CI=1 MODE='a b' npm test", "npm test"],
  ["set -e\n# Build it first.\ncd repo\n\nRUN=7\nmake build\nmake test", "make build"],
  ["OUT=$(mktemp) && make", "OUT=$(mktemp) && make"],
  ["cd repo", "cd repo"],
  ["ENV=test", "ENV=test"],
  ["cdparanoia -B", "cdparanoia -B"],
])("shows what %j does", (command, line) => {
  expect(commandLine(command)).toBe(line);
});
