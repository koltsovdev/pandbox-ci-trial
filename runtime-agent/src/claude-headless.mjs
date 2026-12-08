// Preserve the native JSON stream and exit status while publishing V1 metadata. Headless Claude does not reliably emit the StopFailure hook.
import { StringDecoder } from "node:string_decoder";
import { spawn } from "node:child_process";
import {
  recordClaudeAuthFailure,
  isClaudeAuthFailure,
} from "./claude-auth-observation.mjs";
import { ClaudeContext, contextSettings, headlessArguments } from './claude-context.mjs';
import { sendClaudeContextEvent } from './claude-context-channel.mjs';
const settings = contextSettings();
const context = new ClaudeContext(settings, process.env.PANDBOX_CLAUDE_CONTEXT_WINDOW);
const childEnvironment = {...process.env};
delete childEnvironment.PANDBOX_CLAUDE_CONTEXT_SOCKET;
delete childEnvironment.PANDBOX_CLAUDE_CONTEXT_WINDOW;
const child = spawn("claude", headlessArguments(process.argv.slice(2), settings), {
  env: childEnvironment,
  stdio: ["inherit", "pipe", "inherit"],
});
let observed = false, observation = Promise.resolve();
async function inspect(line) {
  let row;
  try { row = JSON.parse(line); } catch { return; }
  if (!observed && isClaudeAuthFailure(row)) {
    observed = true;
    observation = recordClaudeAuthFailure().catch(() => {});
  }
  for (const event of context.inspect(row)) await sendClaudeContextEvent(event);
}
// Iterate with backpressure so telemetry cannot retain an unbounded stdout tail.
const reading = (async () => {
  let pending = '', discard = false;
  const decoder = new StringDecoder('utf8');
  for await (const chunk of child.stdout) {
    if (!process.stdout.write(chunk)) await new Promise(resolve => process.stdout.once('drain', resolve));
    for (const piece of decoder.write(chunk).split(/(?<=\n)/)) {
      if (!discard) pending += piece;
      if (pending.length > 2 * 1024 * 1024) { pending = ''; discard = true; }
      if (!piece.endsWith('\n')) continue;
      if (!discard) await inspect(pending);
      pending = ''; discard = false;
    }
  }
  if (!discard) pending += decoder.end();
  if (!discard && pending) await inspect(pending);
  for (const event of context.flushCompacts()) await sendClaudeContextEvent(event);
})().catch(() => {});
for (const signal of ["SIGINT", "SIGTERM", "SIGHUP"])
  process.on(signal, () => child.kill(signal));
process.stdout.on("error", () => child.kill("SIGTERM"));
child.on("error", () => {
  process.exitCode = 127;
});
child.on("close", async (code, signal) => {
  await reading;
  // Metadata must never hold a completed CLI open indefinitely.
  await Promise.race([
    observation,
    new Promise((resolve) => {
      const timer = setTimeout(resolve, 750);
      timer.unref();
    }),
  ]);
  if (signal) {
    process.removeAllListeners(signal);
    process.kill(process.pid, signal);
  } else process.exitCode = code ?? 127;
});
