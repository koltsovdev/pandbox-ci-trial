import * as fs from "node:fs/promises";
import { createHash } from "node:crypto";
import { join } from "node:path";

export function terminalGroup(id) {
  return (
    "workloads/pandbox-terminal-" +
    createHash("sha256")
      .update("terminal\0" + id)
      .digest("hex")
      .slice(0, 32)
  );
}

// Runs as trusted infrastructure. Never signals a numeric PID or the sandbox's
// workload parent: only this immutable terminal's kernel-owned cgroup is killed.
export async function cleanupTerminal(request, options = {}) {
  const io = options.fs ?? fs;
  const stateDir = options.stateDir ?? "/var/lib/pandbox-runtime";
  const cgroupRoot = options.cgroupRoot ?? "/sys/fs/cgroup";
  const procRoot = options.procRoot ?? "/proc";
  const sleep =
    options.sleep ??
    ((ms) => new Promise((resolve) => setTimeout(resolve, ms)));
  const unconfirmed = (reason) => ({ confirmed: false, reason });
  const json = async (path) => JSON.parse(await io.readFile(path, "utf8"));
  if (
    !/^[a-zA-Z0-9_-]{1,128}$/.test(request.id ?? "") ||
    request.generation !== 1 ||
    typeof request.incarnation !== "string" ||
    !request.incarnation ||
    typeof request.operation_id !== "string" ||
    !/^[a-f0-9]{64}$/.test(request.fingerprint ?? "")
  )
    return unconfirmed("invalid_identity");
  try {
    const identity = await json(join(stateDir, "runtime.json"));
    if (identity.incarnation !== request.incarnation)
      return unconfirmed("runtime_changed");
    if (!request.contract || identity.contract !== request.contract)
      return unconfirmed("runtime_contract_changed");
    const record = await json(
      join(stateDir, "terminals", request.id + ".json"),
    );
    if (
      record.id !== request.id ||
      record.operation_id !== request.operation_id ||
      record.generation !== request.generation ||
      record.runtime_incarnation !== request.incarnation ||
      record.spec_fingerprint !== request.fingerprint
    )
      return unconfirmed("terminal_changed");
    // An ordered terminate must have fenced any pending open before this probe.
    if (!["stopping", "ended"].includes(record.status))
      return unconfirmed("stop_not_accepted");
    const group = terminalGroup(request.id);
    let supervisor;
    try {
      supervisor = await json(
        join(stateDir, "supervisors", request.id + ".json"),
      );
    } catch (error) {
      if (error.code !== "ENOENT") throw error;
    }
    if (
      supervisor &&
      (supervisor.resource_id !== request.id ||
        (supervisor.runtime_incarnation &&
          supervisor.runtime_incarnation !== request.incarnation) ||
        (supervisor.mode && supervisor.mode !== "terminal") ||
        (supervisor.cgroup && supervisor.cgroup !== "/" + group))
    )
      return unconfirmed("supervisor_changed");
    if (Number((await io.statfs(cgroupRoot)).type) !== 0x63677270)
      return unconfirmed("cgroup_unavailable");
    const populated = async () => {
      try {
        const value = await io.readFile(
          join(cgroupRoot, group, "cgroup.events"),
          "utf8",
        );
        const match = value.match(/^populated ([01])$/m);
        if (!match) throw new Error("invalid cgroup events");
        return match[1] === "1";
      } catch (error) {
        if (error.code === "ENOENT") return false;
        throw error;
      }
    };
    const hasSupervisor = async () => {
      // The supervisor can be alive before its receipt/PID is published. Scan
      // exact argv ownership too, instead of treating a missing receipt as exit.
      for (const name of await io.readdir(procRoot)) {
        if (!/^\d+$/.test(name)) continue;
        let argv;
        try {
          argv = (
            await io.readFile(join(procRoot, name, "cmdline"), "utf8")
          ).split("\0");
        } catch (error) {
          if (error.code === "ENOENT" || error.code === "ESRCH") continue;
          throw error;
        }
        if (
          !argv.includes(
            options.supervisorPath ??
              "/opt/pandbox/runtime/bin/pandbox-supervisor",
          )
        )
          continue;
        const flag = (key) => {
          const equal = argv.find((arg) => arg.startsWith(key + "="));
          if (equal) return equal.slice(key.length + 1);
          const i = argv.indexOf(key);
          return i < 0 ? undefined : argv[i + 1];
        };
        if (
          flag("--resource-id") === request.id &&
          flag("--mode") === "terminal"
        )
          return true;
      }
      return false;
    };
    if (await populated()) {
      if (!request.force) return unconfirmed("processes_remaining");
      await io.writeFile(join(cgroupRoot, group, "cgroup.kill"), "1");
    }
    for (let attempt = 0; attempt < 11; attempt++) {
      if (!(await hasSupervisor()) && !(await populated())) {
        // Recheck the incarnation after all observations before releasing UI state.
        if (
          (await json(join(stateDir, "runtime.json"))).incarnation !==
          request.incarnation
        )
          return unconfirmed("runtime_changed");
        return {
          confirmed: true,
          reason: request.force
            ? "forced_group_drained"
            : "owned_processes_absent",
        };
      }
      if (!request.force) break;
      await sleep(100);
    }
    return unconfirmed("cleanup_not_confirmed");
  } catch {
    return unconfirmed("cleanup_probe_unavailable");
  }
}
