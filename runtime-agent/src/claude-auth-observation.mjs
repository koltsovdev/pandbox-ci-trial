import { mkdir, writeFile, rename, unlink } from "node:fs/promises";
import { join } from "node:path";
import { randomUUID } from "node:crypto";

// Display metadata only; never a credential or an authorization boundary.
export async function recordClaudeAuthFailure(environment = process.env) {
  const revision = Number(environment.PANDBOX_CLAUDE_AUTH_REVISION);
  if (!Number.isSafeInteger(revision) || revision < 1) return;
  const directory = join(environment.HOME || "/home/sandbox", ".pandbox");
  const path = join(directory, `claude-auth-failure-${revision}.json`);
  const temporary = `${path}.${randomUUID()}`;
  try {
    await mkdir(directory, { recursive: true, mode: 0o700 });
    await writeFile(
      temporary,
      JSON.stringify({
        revision,
        time: Date.now(),
        state: "reconnect_required",
      }),
      { mode: 0o600, flag: "wx" },
    );
    await rename(temporary, path);
  } finally {
    await unlink(temporary).catch(() => {});
  }
}

export function isClaudeAuthFailure(row) {
  if (!row || row.parent_tool_use_id || row.agent_id) return false;
  return (
    (["assistant", "system"].includes(row.type) &&
      row.error === "authentication_failed") ||
    (row.type === "result" &&
      row.is_error === true &&
      row.api_error_status === 401)
  );
}
