// Never contribute output or a decision to the user's Claude conversation.
import net from "node:net";
import { recordClaudeAuthFailure } from "./claude-auth-observation.mjs";
const socket = process.env.PANDBOX_CLAUDE_OBSERVER_SOCKET;
if (socket || process.env.PANDBOX_CLAUDE_AUTH_REVISION) {
  const timeout = setTimeout(() => process.exit(0), 750);
  try {
    let input = "";
    for await (const chunk of process.stdin) {
      input += chunk;
      if (input.length > 1048576) process.exit(0);
    }
    const value = JSON.parse(input);
    if (
      value.hook_event_name === "StopFailure" &&
      value.error === "authentication_failed"
    )
      await recordClaudeAuthFailure();
    if (!socket) process.exit(0);
    const event = {};
    for (const key of [
      "hook_event_name",
      "session_id",
      "agent_id",
      "notification_type",
      "effort",
      "model",
      "transcript_path",
      "error",
    ]) {
      if (typeof value[key] === "string" && value[key].length < 4096)
        event[key] = value[key];
    }
    // PostModelSwitch uses model names specific to the switch payload.
    if (typeof value.new_model === "string") event.model = value.new_model;
    event.time = Date.now();
    event.process_identity = process.env.PANDBOX_CLAUDE_PROCESS ?? '';
    const client = net.createConnection(socket, () =>
      client.end(JSON.stringify(event) + "\n"),
    );
    client.on("error", () => process.exit(0));
    client.on("close", () => {
      clearTimeout(timeout);
      process.exit(0);
    });
  } catch {
    process.exit(0);
  }
}
