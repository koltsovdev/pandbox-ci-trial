"""Capture redacted Go stacks after a detected disposable Worker stall."""

from datetime import datetime, timezone
import json
import re
import subprocess

from release_host import CONTEXT, PROJECT, run

HEADER = re.compile(r"goroutine ([0-9]+)(?: [a-zA-Z0-9= ]+)? \[([a-zA-Z0-9 ,/_-]{1,96})\]:")
SYMBOL = re.compile(r"([a-zA-Z0-9_.*\-/\[\],()·]+)\(.*\)")
CREATED = re.compile(r"created by ([a-zA-Z0-9_.*\-/\[\],()·]+)(?: in goroutine ([0-9]+))?")
SOURCE = re.compile(r"\s+([a-zA-Z0-9_./@-]+\.go):([0-9]+)(?: .*)?")


def timestamp(value):
    return datetime.fromisoformat(value.replace("Z", "+00:00"))


def stalled_phase(sample):
    now = timestamp(sample["time"])
    if not sample["worker_present"] or sample["truncated"] or sample.get("default_ready"):
        return None
    if sample["active_claims"] or sample.get("profile_claims") or any(
            slot.get("lease_until") and timestamp(slot["lease_until"]) > now for slot in sample["slots"]):
        return None
    if sample["default_work"].get("phase") == "running":
        return None
    if sample.get("default_artifact", {}).get("status") == "ready":
        return "before_sandbox_confirmation"
    catalogs = sample["catalogs"]
    if (not sample.get("default_desired") and not sample["default_work"] and len(catalogs) == 4
            and all(catalog["latest"].get("version") and catalog["latest"].get("valid_until")
                    and timestamp(catalog["latest"]["valid_until"]) > now for catalog in catalogs)):
        return "before_freeze"
    return None


def stack_frames(raw):
    stacks = []
    stack = None
    frame = None
    for line in raw.decode("utf-8", "replace").splitlines():
        if header := HEADER.fullmatch(line):
            stack = {"id": int(header[1]), "state": header[2], "frames": []}
            stacks.append(stack)
            frame = None
            continue
        if stack is None:
            continue
        if source := SOURCE.fullmatch(line):
            if frame is not None:
                name = source[1]
                frame["file"] = name.rsplit("/", 1)[-1] if name.startswith("/") else name
                frame["line"] = int(source[2])
            frame = None
        elif created := CREATED.fullmatch(line):
            frame = {"created_by": created[1]}
            if created[2]:
                frame["parent"] = int(created[2])
            stack["frames"].append(frame)
        elif symbol := SYMBOL.fullmatch(line):
            frame = {"function": symbol[1]}
            stack["frames"].append(frame)
        else:
            frame = None
    return [stack for stack in stacks if stack["frames"]]


def capture_goroutines(engine, since, reason, path, observe):
    result = {"schema": 1, "reason": reason, "trigger_at": since, "capture": "unavailable", "goroutines": []}
    try:
        container = engine.call(["ps", "--no-trunc", "--filter", f"label=com.docker.compose.project={PROJECT}",
                                 "--filter", "label=com.docker.compose.service=tool-worker",
                                 "--format", "{{.ID}}"], timeout=4).strip()
        if not re.fullmatch(r"[a-f0-9]{64}", container):
            raise ValueError("trial Worker is missing or ambiguous")
        item = engine.inspect("container", container)
        labels = item["Config"]["Labels"]
        if (item["Id"] != container or item["State"]["Running"] is not True
                or labels.get("com.docker.compose.project") != PROJECT
                or labels.get("com.docker.compose.service") != "tool-worker"
                or item["Config"]["Entrypoint"] != ["/usr/local/bin/pandbox-tool-worker"]):
            raise ValueError("trial Worker identity differs")
        result["before_signal"] = observe(engine)
        result["signal_at"] = datetime.now(timezone.utc).isoformat(timespec="microseconds").replace("+00:00", "Z")
        engine.call(["kill", "--signal", "QUIT", container], timeout=6)
        try:
            engine.call(["wait", container], timeout=5)
        except (ValueError, subprocess.SubprocessError):
            pass
        logs = run(["docker", "--context", CONTEXT, "logs", "--since", result["signal_at"], container],
                   env=engine.environment, timeout=8, success=False)
        if logs.returncode == 0 and len(logs.stdout) + len(logs.stderr) <= 4 * 1024 * 1024:
            result["goroutines"] = stack_frames(logs.stdout + b"\n" + logs.stderr)
            if result["goroutines"]:
                result["capture"] = "ok"
    except (KeyError, ValueError, OSError, subprocess.SubprocessError):
        pass
    path.write_text(json.dumps(result, indent=2) + "\n")
    path.chmod(0o644)
    if result["goroutines"]:
        # Preserve stderr's exact frame names and states without retaining args, addresses or arbitrary log text.
        lines = []
        for stack in result["goroutines"]:
            lines.append(f"goroutine {stack['id']} [{stack['state']}]:")
            for frame in stack["frames"]:
                symbol = frame.get("function")
                if symbol is None:
                    symbol = "created by " + frame["created_by"]
                    if "parent" in frame:
                        symbol += f" in goroutine {frame['parent']}"
                else:
                    symbol += "(<redacted>)"
                lines.append(symbol)
                if "file" in frame:
                    lines.append(f"\t{frame['file']}:{frame['line']}")
            lines.append("")
        stderr = path.with_suffix(".stderr.txt")
        stderr.write_text("\n".join(lines))
        stderr.chmod(0o644)
    print("Trial Worker goroutine capture", reason, result["capture"], len(result["goroutines"]), flush=True)
