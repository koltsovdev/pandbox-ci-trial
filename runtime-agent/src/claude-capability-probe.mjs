// Exercise the installed, immutable CLI against a loopback Anthropic fixture.
// No production credentials or upstream inference are used by artifact probes.
import { startClaudeProviderFixture } from "./claude-provider-fixture.mjs";
import { runClaudeProbe } from "./claude-probe-process.mjs";
import { removeProbeHome } from "./claude-probe-cleanup.mjs";
import { probeClaudeTUI } from "./claude-tui-probe.mjs";
import { PROBE_TIMEOUT_EXIT_CODE, ProbeTimeoutError } from "./claude-probe-timeout.mjs";
import {
  mkdtemp,
  mkdir,
  writeFile,
  readFile,
  readdir,
} from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { randomUUID } from "node:crypto";
const binary = process.argv[2] || "claude";
const home = await mkdtemp(join(tmpdir(), "pandbox-claude-capability-"));
const roles = {};
let verdict;
let server;
let requests = 0;
const env = {
  HOME: home,
  PATH: process.env.PATH,
  DISABLE_UPDATES: "1",
  CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC: "1",
  TERM: "xterm-256color",
};
const run=(args,extra,prompt)=>runClaudeProbe(binary,home,env,args,extra,prompt);
const verified = (role) => (roles[role] = { status: "verified" });
try {
  await run(["--version"]);
  const auth = JSON.parse(
    await run(["auth", "status"], {
      CLAUDE_CODE_OAUTH_TOKEN: "pandbox-synthetic-token",
    }),
  );
  if (!auth.loggedIn || auth.authMethod !== "oauth_token")
    throw new Error("OAuth environment not recognized");
  verified("auth_status");
  verified("credentials");
  const fixture = await startClaudeProviderFixture(()=>requests++);
  server=fixture.server;
  const provider=fixture.provider;
  const id = randomUUID(),
    eventsFile = join(home, "events.jsonl");
  const hook = join(home, "hook.cjs");
  await writeFile(
    hook,
    `let b='';process.stdin.on('data',c=>b+=c);process.stdin.on('end',()=>{const v=JSON.parse(b);require('fs').appendFileSync(${JSON.stringify(eventsFile)},JSON.stringify({type:v.hook_event_name,id:v.session_id,path:v.transcript_path})+'\\n');});`,
  );
  const settings = join(home, "settings.json");
  await writeFile(
    settings,
    JSON.stringify({
      hooks: Object.fromEntries(
        ["SessionStart", "UserPromptSubmit", "Stop"].map((event) => [
          event,
          [
            {
              hooks: [
                {
                  type: "command",
                  command: `${process.execPath} ${hook}`,
                  timeout: 2,
                },
              ],
            },
          ],
        ]),
      ),
    }),
  );
  const base = [
    "-p",
    "--model",
    "sonnet",
    "--effort",
    "low",
    "--tools",
    "",
    "--output-format",
    "stream-json",
    "--verbose",
    "--settings",
    settings,
  ];
  const first = (await run([...base, "--session-id", id], provider))
    .trim()
    .split("\n")
    .map((line) => JSON.parse(line));
  if (
    !first.some((e) => e.type === "result" && !e.is_error) ||
    !first.some((e) => e.type === "system" && e.session_id === id)
  )
    throw new Error("headless result missing");
  verified("headless");
  const next = (await run([...base, "--resume", id], provider))
    .trim()
    .split("\n")
    .map((line) => JSON.parse(line));
  if (
    !next.some((e) => e.type === "result" && !e.is_error && e.session_id === id)
  )
    throw new Error("resume changed identity");
  verified("resume");
  const events = (await readFile(eventsFile, "utf8"))
    .trim()
    .split("\n")
    .map((line) => JSON.parse(line));
  for (const type of ["SessionStart", "UserPromptSubmit", "Stop"])
    if (!events.some((e) => e.type === type && e.id === id))
      throw new Error("observer event missing");
  verified("hooks");
  const path = events.find((e) => e.id === id && e.path)?.path;
  if (
    !path?.startsWith(home + "/.claude/projects/") ||
    !path.endsWith("/" + id + ".jsonl")
  )
    throw new Error("transcript binding missing");
  const history = (await readFile(path, "utf8"))
    .trim()
    .split("\n")
    .map((line) => JSON.parse(line));
  if (
    !history.some((e) => e.type === "user" && e.sessionId === id) ||
    !history.some((e) => e.type === "assistant" && e.sessionId === id)
  )
    throw new Error("history unavailable");
  verified("history");
  const schema = JSON.stringify({
    type: "object",
    properties: { summary: { type: "string" } },
    required: ["summary"],
    additionalProperties: false,
  });
  const recap = JSON.parse(
    await run(
      [
        "-p",
        "--safe-mode",
        "--model",
        "sonnet",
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
      provider,
    ),
  );
  if (
    recap.is_error ||
    recap.structured_output?.summary !== "Pandbox fixture summary"
  )
    throw new Error("structured recap unavailable");
  verified("recap");
  await probeClaudeTUI({binary,home,env,provider,settings,requestCount:()=>requests});
  verified('plain_tui');
  verdict = roles;
} catch (error) {
  console.error(
    "Claude artifact behavior could not be verified: " + error.message,
  );
  // A step that missed its time window is retried by the worker; any other
  // failure is a behavior mismatch of this Claude version.
  process.exitCode = error instanceof ProbeTimeoutError ? PROBE_TIMEOUT_EXIT_CODE : 1;
} finally {
  if (server) {
    server.closeAllConnections();
    await new Promise((resolve) => server.close(resolve));
  }
  // The verdict is printed only after HOME is gone, so it carries the cleanup
  // outcome to the tool worker, which logs it. A failed run has no verdict;
  // its stderr is kept as the check's diagnostic.
  const cleanup = await removeProbeHome(home);
  if (verdict) console.log(JSON.stringify({ ...verdict, home_cleanup: cleanup }));
  else if (cleanup.status !== "removed")
    console.error("Claude probe could not remove its temporary HOME: " + cleanup.code);
}
