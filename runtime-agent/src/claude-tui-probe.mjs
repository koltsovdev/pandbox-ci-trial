import pty from 'node-pty';
import { writeFile } from 'node:fs/promises';
import { join } from 'node:path';
import { ProbeTimeoutError } from "./claude-probe-timeout.mjs";
// The TUI step polls 40 times every 250 ms: a fixed 10 s window.
const TUI_POLLS = 40, TUI_POLL_MS = 250;
const TUI_ARGS = ["--model", "sonnet", "--effort", "low", "--tools", ""];

function fixtureCompleted(screen, requestCount, before) {
  return requestCount() > before && screen.replace(/\x1b\[[0-9;?]*[A-Za-z]|\s/g, "").includes("Pandboxfixtureresponse");
}

// An exited TUI is a confirmed behavior failure of this Claude version, never
// a timing failure: report how it ended instead of the time window.
function exitedFailure(exit) {
  const how = exit.signal ? `signal ${exit.signal}` : `exit ${exit.exitCode}`;
  return new Error(`TUI exited (${how}) before completing the fixture`);
}

// probeClaudeTUI drives the plain TUI against the loopback fixture. Only a TUI
// that is still running at the fixed deadline is a ProbeTimeoutError (retried
// by the worker); a TUI that exited first is an ordinary mismatch.
// fixture: {binary, home, env, provider, settings, requestCount}, where
// requestCount() reports how many requests the loopback provider served.
export async function probeClaudeTUI(fixture, spawnTerminal = pty.spawn) {
  const { binary, home, env, provider, settings, requestCount } = fixture;
  await writeFile(
    join(home, ".claude.json"),
    JSON.stringify({
      hasCompletedOnboarding: true,
      theme: "dark",
      projects: {
        [home]: {
          hasTrustDialogAccepted: true,
          hasCompletedProjectOnboarding: true,
        },
      },
    }),
  );
  const before = requestCount();
  const terminal = spawnTerminal(binary, [...TUI_ARGS, "--settings", settings], { cwd: home, env: { ...env, ...provider }, cols: 120, rows: 40 });
  let screen = "";
  let exit = null;
  terminal.onData((data) => {
    screen = (screen + data).slice(-32768);
  });
  const exited = new Promise((resolve) => {
    terminal.onExit((event) => {
      exit = event;
      resolve();
    });
  });
  try {
    for (let i = 0; i < TUI_POLLS; i++) {
      await new Promise((resolve) => setTimeout(resolve, TUI_POLL_MS));
      if (fixtureCompleted(screen, requestCount, before)) return;
      if (exit) throw exitedFailure(exit);
      if (i === 6 || i === 12) terminal.write("\r");
      if (i === 18) terminal.write("Pandbox fixture prompt\r");
    }
    if (fixtureCompleted(screen, requestCount, before)) return;
    if (exit) throw exitedFailure(exit);
    throw new ProbeTimeoutError("TUI fixture did not complete within " + (TUI_POLLS * TUI_POLL_MS) / 1000 + "s");
  } finally {
    if (!exit) {
      terminal.kill("SIGKILL");
      // The caller removes HOME as soon as this probe settles.
      await exited;
    }
  }
}
