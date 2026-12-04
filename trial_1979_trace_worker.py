"""Bind the trial-only Worker binary into the exact-B stock Compose graph."""

from contextlib import contextmanager
import hashlib
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import time

from release_host import PROJECT


WORKER_PATH = "/usr/local/bin/pandbox-tool-worker"


@contextmanager
def trace_worker(engine, state, work):
    payload = work / "trace-worker"
    identity = json.loads((payload / "trace-build.json").read_bytes())
    binary = payload / "pandbox-tool-worker"
    if (identity["base"] != "3ab2ee789c80cf32658b8f13e9c5333a80becb42"
            or identity["source"] != os.environ["TRIAL_TRACE_SHA"]
            or hashlib.file_digest(binary.open("rb"), "sha256").hexdigest() != identity["sha256"]):
        raise ValueError("trial trace Worker identity differs")
    binary.chmod(0o555)
    bind = {"type": "bind", "source": str(binary), "target": WORKER_PATH, "read_only": True}
    override = payload / "trace-compose.json"
    override.write_text(json.dumps({"services": {"tool-worker": {"volumes": [bind]}}}))
    scripts = payload / "bin"
    scripts.mkdir()
    docker = shutil.which("docker", path=engine.environment["PATH"])
    if docker is None or not os.path.isabs(docker):
        raise ValueError("stock Docker launcher is unavailable")
    launcher = scripts / "docker"
    launcher.write_text(f'''#!/usr/bin/python3
from pathlib import Path
import os
import sys
args = sys.argv[1:]
if (args[:1] == ["compose"] and "--project-name" in args and "--file" in args
        and args[args.index("--project-name") + 1] == {PROJECT!r}):
    i = args.index("--file")
    if args.count("--file") != 1 or Path(args[i + 1]).name != "compose.yaml":
        raise RuntimeError("trial compose command changed")
    args[i + 2:i + 2] = ["--file", {str(override)!r}]
os.execv({docker!r}, [{docker!r}, *args])
''')
    launcher.chmod(0o555)
    original_path = engine.environment["PATH"]
    engine.environment["PATH"] = str(scripts) + ":" + original_path
    try:
        yield
    finally:
        engine.environment["PATH"] = original_path
        output = work / "worker-preparation-trace.json"
        result = {"build": identity, "capture": "unavailable"}
        try:
            worker = engine.call(["ps", "--no-trunc", "--filter", f"label=com.docker.compose.project={PROJECT}",
                                  "--filter", "label=com.docker.compose.service=tool-worker", "--format", "{{.ID}}"],
                                 timeout=4).strip()
            if not re.fullmatch(r"[a-f0-9]{64}", worker):
                raise ValueError("trial Worker not running")
            info = engine.inspect("container", worker)
            mounts = [m for m in info["Mounts"] if m["Destination"] == WORKER_PATH]
            if (len(mounts) != 1 or mounts[0]["Source"] != str(binary) or mounts[0]["RW"]
                    or info["Id"] != worker or info["RestartCount"] != 0):
                raise ValueError("trace Worker mount or process differs")
            engine.call(["kill", "--signal", "USR2", worker], timeout=4)
            trace = state / "worker/default-trace.json"
            for _ in range(50):
                if trace.is_file():
                    break
                time.sleep(0.1)
            if trace.stat().st_size > 12 * 1024 * 1024:
                raise ValueError("trial trace exceeds its artifact budget")
            dump = json.loads(trace.read_bytes())
            if not dump.get("events"):
                raise ValueError("trial trace is empty")
            result.update({"capture": "ok", "worker_container": worker, **dump})
        except (ValueError, KeyError, OSError, subprocess.SubprocessError):
            pass
        output.write_text(json.dumps(result, separators=(",", ":")) + "\n")
        output.chmod(0o644)
        print("Trial Worker trace capture", result["capture"], len(result.get("events", [])), flush=True)
