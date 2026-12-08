import { spawn } from 'node:child_process';
import { ProbeTimeoutError } from "./claude-probe-timeout.mjs";
// Each CLI call has a fixed window; exceeding it is a timing failure, not a
// behavior mismatch. The window is deliberately not configurable here.
export const CLI_CALL_TIMEOUT_MS = 15000;
export async function runClaudeProbe(binary, home, env, args, extra = {}, prompt = "Pandbox fixture prompt") {
  const child = spawn(binary, args, {
    cwd: home,
    env: { ...env, ...extra },
    stdio: ["pipe", "pipe", "pipe"],
  });
  let out = "",
    err = "";
  child.stdout.on("data", (chunk) => {
    out += chunk;
    if (out.length > 2 * 1024 * 1024) child.kill("SIGKILL");
  });
  child.stderr.on("data", (chunk) => {
    err += chunk;
    if (err.length > 32768) child.kill("SIGKILL");
  });
  let timedOut = false;
  const timer = setTimeout(() => {
    timedOut = true;
    child.kill("SIGKILL");
  }, CLI_CALL_TIMEOUT_MS);
  try {
    await new Promise((resolve, reject) => {
      child.once("error", reject);
      child.once("exit", (code) =>
        timedOut
          ? reject(new ProbeTimeoutError("CLI command did not finish within " + CLI_CALL_TIMEOUT_MS / 1000 + "s: " + args.filter((x) => x.startsWith("-")).join(" ")))
          : code === 0
          ? resolve()
          : reject(
              new Error(
                "CLI command failed: " +
                  args.filter((x) => x.startsWith("-")).join(" ") +
                  " exit=" +
                  code +
                  " " +
                  err.slice(0, 512),
              ),
            ),
      );
      child.stdin.on("error", () => {});
      child.stdin.end(prompt);
    });
    return out;
  } finally {
    clearTimeout(timer);
  }
}
