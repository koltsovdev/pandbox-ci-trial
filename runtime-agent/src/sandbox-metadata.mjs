// One authenticated manager subscription per sandbox. It carries metadata,
// never PTY output or input, and uses the existing bounded channel writer.
const keys = [
  "id",
  "generation",
  "operation_id",
  "title",
  "title_revision",
  "status",
  "runtime_incarnation",
  "controller_epoch",
  "controller_id",
  "display_state",
  "display_reason",
  "earliest_cursor",
  "latest_cursor",
  "output_truncated",
  "display_cursor",
  "exit_code",
  "end_reason",
  "cleanup_status",
  "cleanup_reason",
  "started_at",
  "stop_requested_at",
  "ended_at",
  "detected_at",
  "closed",
  "launch_kind",
  "agent",
  "process_profile_id",
  "process_profile_digest",
  "process_spec_digest",
  "supervisor_pid",
  "payload_pid",
];
export function agentObservationCurrent(owner) {
  const agent = owner.terminal.agent;
  return Boolean(
    agent && owner.agentObserverHealthy && owner.agentProcessAlive,
  );
}
export function terminalMetadata(terminal) {
  return Object.fromEntries(
    keys
      .filter((key) => terminal[key] !== undefined)
      .map((key) => [key, terminal[key]]),
  );
}
function signature(terminal) {
  const agent = terminal.agent && {
    ...terminal.agent,
    observed_at: undefined,
    revision: undefined,
  };
  return JSON.stringify({
    ...terminal,
    agent,
    earliest_cursor: undefined,
    latest_cursor: undefined,
    display_cursor: undefined,
    output_truncated: undefined,
  });
}
export function createSandboxMetadata({
  incarnation,
  inventory,
  healthyAgents,
  send,
  schedule = setInterval,
}) {
  const subscribers = new Set();
  const known = new Map();
  const frame = (client, value) =>
    send(client, { ...value, runtime_incarnation: incarnation });
  const subscribe = (client) => {
    subscribers.add(client);
    frame(client, { type: "sandbox.snapshot.begin" });
    for (const terminal of inventory()) {
      const value = terminalMetadata(terminal);
      known.set(value.id, signature(value));
      frame(client, { type: "sandbox.terminal", terminal: value });
    }
    frame(client, { type: "sandbox.snapshot.end" });
  };
  const publish = (terminal) => {
    if (!subscribers.size) return;
    const value = terminalMetadata(terminal);
    const next = signature(value);
    if (known.get(value.id) === next) return;
    if (value.closed || value.status === "ended") known.delete(value.id);
    else known.set(value.id, next);
    for (const client of subscribers)
      frame(client, { type: "sandbox.terminal", terminal: value });
  };
  const heartbeat = () => {
    if (!subscribers.size) return;
    const agents = healthyAgents();
    for (const client of subscribers)
      frame(client, { type: "sandbox.heartbeat", agents });
  };
  const timer = schedule(heartbeat, 5000);
  timer.unref?.();
  return {
    subscribe,
    publish,
    detach: (client) => {
      subscribers.delete(client);
      if (!subscribers.size) known.clear();
    },
    close: () => {
      clearInterval(timer);
      subscribers.clear();
      known.clear();
    },
  };
}
