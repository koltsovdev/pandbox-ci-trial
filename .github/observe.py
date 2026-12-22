"""Observe the signed upgrade in isolation. No proof or release is produced."""
from pathlib import Path
import json
import re
import time
import sys

sys.path.insert(0, str(Path("candidate/.github/release").resolve()))
import release_acceptance
import release_host
from release_bundle import read_signed
from release_tag import ReleaseTag

TAG = ReleaseTag(**{
    "repository": "koltsovdev/pandbox",
    "repository_id": 1478543302,
    "run_attempt": 1,
    "run_id": 51182085103,
    "source": "bb603f748b6ab21817713223035743d443b19be1",
    "tag_object": "c71f05670fc68ed18f7b0b5d906ac4d5eb7d92fb",
    "tree": "758518dc2a51c13ee39f2cc9b4d1dbd181a285c4",
    "version": "v0.1.6",
    "workflow_sha256": "d77150cb82cd7f225857964ef6f993b53c9c374b650c07ffe77bc9fc1a71a20f"
})
RECEIPT = "ea18b682f5ec404cc178d95f28d98e86a1f5445e1e3a998ed70962b5167df28e"
STAGES = set(b"preflight candidate_bundle candidate_images candidate_infrastructure candidate_ipc pre_update_backup candidate_first_start candidate_readiness no_write_return restore_backup_verification restore_mongo restore_credentials restored_first_start restored_readiness".split())

# Report only source positions and room categories. No paths,
# local variables, command arguments, exception messages or captured output.
TRACE = r"""
import sys
def observe(frame, event, arg):
    name = frame.f_code.co_filename.rsplit("/", 1)[-1]
    if name not in ("prepared-update.py", "systemd_pool.py", "public_update.py",
                    "public_release.py", "mongo_backup.py", "install.py"):
        return None
    frame.f_trace_lines = name == "prepared-update.py" and frame.f_code.co_name == "open_rooms"
    if frame.f_trace_lines and event == "return" and isinstance(arg, tuple):
        print("room-summary", int(arg[0]), len(arg[1]), file=sys.stderr)
    if frame.f_trace_lines and event == "line" and frame.f_lineno == 775:
        row = frame.f_locals["item"]
        kind = row["role"]
        if kind not in ("workspace", "service", "tool-installer"):
            kind = "other"
        print("room-category", kind, int(bool(row["unit"])), file=sys.stderr)
    if event == "exception":
        category = arg[0].__name__
        if category not in ("ValueError", "OSError", "FileNotFoundError", "Refusal",
                            "CalledProcessError", "TimeoutExpired", "TypeError", "KeyError",
                            "AssertionError", "AttributeError", "RuntimeError", "BusySlice", "SystemctlError"):
            return observe
        print("location", name, frame.f_lineno, category, file=sys.stderr)
    return observe
if "update" in sys.argv:
    sys.settrace(observe)
"""

original = release_host.run

def observe_command(command, **options):
    result = original(command, **options)
    if command[0] == "python3" and "update" in command:
        print("update return code", result.returncode, flush=True)
        positions = []
        for line in result.stderr.splitlines():
            if re.fullmatch(rb"room-(?:category (?:workspace|service|tool-installer|other) [01]|summary [01] [0-9]{1,4})", line):
                print(line.decode(), flush=True)
            stage = line.removeprefix(b"Pandbox public operation stage: ")
            if stage != line and stage in STAGES:
                print("stage", stage.decode(), flush=True)
            if re.fullmatch(rb"location (?:prepared-update|systemd_pool|public_update|public_release|mongo_backup|install)\.py [0-9]{1,5} (?:ValueError|OSError|FileNotFoundError|Refusal|CalledProcessError|TimeoutExpired|TypeError|KeyError|AssertionError|AttributeError|RuntimeError|BusySlice|SystemctlError)", line):
                positions.append(line.decode())
        for position in positions[-25:]:
            print(position, flush=True)
    return result


# Count only categories, never container, account or installation identifiers.
SESSIONS = """print(JSON.stringify(db.getSiblingDB("pandbox").sessions.find(
    {status:{$ne:"deleted"}, owner_id:{$ne:"internal-environment-probe"}},
    {_id:1}).limit(1).maxTimeMS(2000).hasNext()))"""
FORMAT = ('{"state":{{json .State}},"role":{{json (.Label "io.pandbox.role")}},'
          '"confirmation":{{json (.Label "io.pandbox.environment-confirmation")}},'
          '"session":{{json (.Label "io.pandbox.session-id")}},"unit":{{json (.Label "io.pandbox.tool-unit-attempt")}}}')


def activity(engine, installation):
    counts = dict(workspace=0, service=0, installer=0, unit=0, confirmation=0)
    for row in engine.call(["ps", "-a", "--no-trunc", "--filter", "label=io.pandbox.managed=true",
                            "--filter", "label=io.pandbox.installation-id=" + installation,
                            "--format", FORMAT], timeout=10).splitlines():
        item = json.loads(row)
        if item["confirmation"] == "true":
            counts["confirmation"] += 1
        elif item["role"] in ("workspace", "service"):
            counts[item["role"]] += 1
        elif item["state"] == "running":
            if item["unit"]:
                counts["unit"] += 1
            elif item["role"] == "tool-installer" and not item["session"].startswith("auth-cleanup-"):
                counts["installer"] += 1
    return counts


def wait_idle(engine, state):
    receipt = (state / "deployment.json").read_bytes()
    installation = json.loads(receipt)["installation_id"]
    mongo, _ = release_acceptance.mongo(engine)
    start = time.monotonic()
    previous = idle = None
    while time.monotonic() - start < 360:
        current = activity(engine, installation)
        now = time.monotonic()
        if current != previous or idle is not None and now - idle >= 45:
            sessions = release_acceptance.mongo_command(engine, mongo, SESSIONS)
            if sessions not in ("true", "false"):
                raise ValueError()
            print("activity", int(now - start), "sessions", sessions, current, flush=True)
            if sessions != "false" or current["workspace"] or current["service"]:
                raise release_host.AcceptanceError("unexpected_rooms")
            previous = current
        if current["unit"] or current["installer"]:
            idle = None
        elif idle is None:
            idle = now
        elif now - idle >= 45:
            if (state / "deployment.json").read_bytes() != receipt:
                raise ValueError()
            return
        time.sleep(2)
    raise release_host.AcceptanceError("preparation_busy")


install = release_host.Engine.install


def observe_install(engine, bootstrap, *args, **options):
    if args[:1] == ("update",):
        wait_idle(engine, Path(args[args.index("--state-dir") + 1]))
    return install(engine, bootstrap, *args, **options)


def main():
    signed = read_signed(Path(sys.argv[1]), TAG, RECEIPT)
    print("Verified both archives and signed installer", flush=True)
    release_host.ASSET_LAUNCHER = TRACE + release_host.ASSET_LAUNCHER
    release_host.Engine.install = observe_install
    release_host.run = observe_command
    release_acceptance.restore(signed)
    print("Upgrade and restore completed", flush=True)

if __name__ == "__main__":
    try:
        main()
    except release_host.AcceptanceError as error:
        if error.code in {"unexpected_rooms", "preparation_busy", "host_engine", "archived_baseline", "installer", "update_restore", "loopback_assets",
                           "installer_default_preparation", "harness_github_resolver_unavailable"}:
            print("Acceptance stage", error.code)
        raise SystemExit("Acceptance did not pass") from None
    except Exception:
        raise SystemExit("Trial did not complete") from None
