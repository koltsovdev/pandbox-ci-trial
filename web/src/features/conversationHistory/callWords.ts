import { numberField, objectField, textField, toolDetails, type HistoryRow } from "./rows";
import type { HistoryEvent } from "./types";

/** What a call is called everywhere: in the line of the work, in the list, in its own card. */
export type CallWords = { text: string; code?: boolean };

function parseToolArgs(value: string): HistoryEvent["data"] {
  try {
    const data = JSON.parse(value);
    if (data && typeof data === "object" && !Array.isArray(data)) return data;
  } catch {
    // Retained input may be truncated. Keep its recorded text visible.
  }
}

const baseName = (path: string) => path.split("/").filter(Boolean).at(-1) ?? path;

// A long command is stored without its end, so the closing quote may be missing.
const shell = /^(?:\S*\/)?(?:ba|z)?sh -l?c (["']?)([\s\S]*?)\1?$/;
const preamble = /^(?:cd(?:\s+(?:"[^"]*"|'[^']*'|[^\s;&|]+))?\s*(?:;|&&)\s*|[A-Za-z_]\w*=(?:"[^"$`]*"|'[^']*'|[^\s;&|()`"']*)(?:\s*(?:;|&&)\s*|\s+))+/;
const idle = /^(?:$|#|cd(?:\s|$)|set\s+[-+]|[A-Za-z_]\w*=(?:"[^"$`]*"|'[^']*'|[^\s;&|()`"']*)$)/;

/** The first line of a command that does something, without the shell that runs it and where it starts. */
export function commandLine(command: string) {
  const wrapped = shell.exec(command.trim());
  const script = wrapped ? wrapped[1] === "'" ? wrapped[2].replaceAll(`'\\''`, "'") : wrapped[2] : command;
  const lines = script.split("\n").map(line => line.trim().replace(preamble, ""));
  return lines.find(line => !idle.test(line)) ?? script.trim().split("\n")[0];
}

export function callInput(name: string, input: string) {
  if (!/^\s*\{/.test(input)) return input;
  switch (name.toLowerCase()) {
    case "bash":
    case "shell":
      return textField(parseToolArgs(input), "command") ?? input;
    case "read":
    case "edit":
    case "write":
    case "file_change":
      return textField(parseToolArgs(input), "file_path") ?? input;
    default:
      return input;
  }
}

export function callWords(row: HistoryRow): CallWords {
  const { data, input } = toolDetails(row);
  const name = textField(data, "name") ?? "Tool";
  const description = textField(data, "description");
  if (description) return { text: description };
  const action = objectField(data, "action");
  const file = action?.kind === "read" ? textField(action, "name") : undefined;
  if (file) return { text: `Read ${file}` };
  if (!input) return { text: name };
  const value = callInput(name, input);
  switch (name.toLowerCase()) {
    case "shell":
    case "bash":
      return { text: commandLine(value), code: true };
    case "read":
      return { text: `Read ${baseName(value)}` };
    case "grep":
    case "glob":
    case "web_search": {
      const args = /^\s*\{/.test(input) ? parseToolArgs(input) : undefined;
      return { text: `Search “${textField(args, "pattern") ?? textField(args, "query") ?? textField(args, "path") ?? input}”` };
    }
    case "edit":
    case "write":
      return { text: `Edit ${baseName(value)}` };
    case "file_change":
      return { text: `Edit ${value.split(", ").map(baseName).join(", ")}` };
    default:
      return { text: name };
  }
}

export function callFailed(row: HistoryRow) {
  const { data } = toolDetails(row);
  const exit = numberField(data, "exit_code");
  return data?.is_error === true || (exit !== undefined && exit !== 0);
}
