import { mkdtemp, rm } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { spawn } from "node:child_process";
const input = JSON.parse(Buffer.from(process.argv[2], "base64").toString());
const directory = await mkdtemp(join(tmpdir(), "pandbox-claude-recap-"));
try {
  const schema = JSON.stringify({
    type: "object",
    properties: { summary: { type: "string" } },
    required: ["summary"],
    additionalProperties: false,
  });
  const child = spawn(
    "/opt/pandbox/runtime/bin/pandbox-claude-launch",
    [
      "-p",
      "--safe-mode",
      "--model",
      "haiku",
      "--effort",
      "low",
      "--tools",
      "",
      "--no-session-persistence",
      "--output-format",
      "json",
      "--json-schema",
      schema,
    ],
    {
      cwd: directory,
      stdio: ["pipe", "pipe", "ignore"],
      env: { ...process.env, PANDBOX_CLAUDE_OBSERVER_SOCKET: "" },
    },
  );
  let output = "";
  child.stdout.on("data", (data) => {
    output += data;
    if (output.length > 65536) child.kill("SIGKILL");
  });
  const timer = setTimeout(() => child.kill("SIGKILL"), 60000);
  const prompt = recapPrompt(input);
  try {
    await new Promise((resolve, reject) => {
      child.once("error", reject);
      child.once("close", (code) =>
        code === 0 ? resolve() : reject(new Error("Claude recap unavailable")),
      );
      child.stdin.on("error", () => {});
      child.stdin.end(prompt);
    });
  } finally {
    clearTimeout(timer);
  }
  const response = JSON.parse(output);
  if (response.is_error) throw new Error("Claude recap failed");
  const result = response.structured_output ?? JSON.parse(response.result);
  if (typeof result.summary !== "string" || !result.summary.trim())
    throw new Error("empty recap");
  const usage = recapUsage({
    input_tokens: response.usage?.input_tokens,
    output_tokens: response.usage?.output_tokens,
    cached_input_tokens: response.usage?.cache_read_input_tokens,
    cache_write_input_tokens: response.usage?.cache_creation_input_tokens,
  });
  console.log(JSON.stringify({ summary: result.summary, usage }));
} finally {
  await rm(directory, { recursive: true, force: true });
}
