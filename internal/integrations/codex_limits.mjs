// Asks the provider once for the usage limits of the connected subscription.
// It runs beside the login owner and must not disturb it: the app-server gets a
// temporary home with a copy of the access-only projection, so it can neither
// refresh nor change the login. Arguments: the projection, then codex options.
import { spawn } from "node:child_process";
import { mkdtempSync, readdirSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { createInterface } from "node:readline";

const prefix = "pandbox-codex-limits-";
const deadline = 8_000; // before the outer timeout, which kills without cleanup
let codex, ended;
const remove = path => rmSync(path, { recursive: true, force: true });

async function readLimits([projection, ...options]) {
  // Runs do not overlap: a home that is still here was left by a killed one.
  for (const name of readdirSync(tmpdir())) if (name.startsWith(prefix)) remove(join(tmpdir(), name));
  let auth;
  try { auth = readFileSync(projection, "utf8"); } catch { throw new Error("projection_unavailable"); }
  if (JSON.parse(auth).tokens?.refresh_token) throw new Error("projection_can_refresh");
  const home = mkdtempSync(join(tmpdir(), prefix));
  try {
    writeFileSync(join(home, "auth.json"), auth, { mode: 0o600 });
    return await ask(home, options);
  } finally {
    remove(home);
  }
}

async function ask(home, options) {
  codex = spawn("codex", [...options, "app-server", "--listen", "stdio://"], {
    cwd: home, env: { ...process.env, HOME: home, CODEX_HOME: home }, stdio: ["pipe", "pipe", "ignore"],
  });
  ended = new Promise(resolve => codex.once("error", () => resolve("codex_unavailable")).once("exit", () => resolve("codex_exited")));
  codex.stdin.on("error", () => {});
  const send = message => codex.stdin.write(JSON.stringify(message) + "\n");
  try {
    return await new Promise((resolve, reject) => {
      const fail = reason => reject(new Error(reason));
      ended.then(fail);
      setTimeout(fail, deadline, "codex_timeout").unref();
      createInterface({ input: codex.stdout }).on("line", line => {
        let message;
        try { message = JSON.parse(line); } catch { return; }
        if (message.method) return;
        if (message.error) fail("limits_rejected");
        else if (message.id === 1) {
          send({ method: "initialized" });
          send({ id: 2, method: "account/rateLimits/read", params: {} });
        } else if (message.id === 2) resolve(message.result);
      });
      send({ id: 1, method: "initialize", params: { clientInfo: { name: "pandbox-limits", version: "1" }, capabilities: { experimentalApi: true } } });
    });
  } finally {
    codex.kill("SIGTERM");
    await Promise.race([ended, new Promise(resolve => setTimeout(resolve, 1_000).unref())]);
  }
}

try {
  console.log(JSON.stringify(await readLimits(process.argv.slice(1))));
} catch (error) {
  // Only a fixed code leaves: other messages can name files or quote answers.
  console.log(/^[a-z_]{1,40}$/.test(error.message) ? error.message : "limits_failed");
  process.exitCode = 1;
}
// Codex ignores SIGTERM while the provider owes it an answer. The outer timeout
// leads this process group, so nothing but this command is in it.
if (codex?.pid && codex.exitCode === null && codex.signalCode === null) process.kill(0, "SIGKILL");
