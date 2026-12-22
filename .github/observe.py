"""Observe the signed upgrade in isolation. No proof or release is produced."""
from pathlib import Path
import json
import re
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

# Report only source positions inside the signed maintenance code. No paths,
# local variables, command arguments, exception messages or captured output.
TRACE = r"""
import sys
def observe(frame, event, arg):
    name = frame.f_code.co_filename.rsplit("/", 1)[-1]
    if name not in ("prepared-update.py", "systemd_pool.py", "public_update.py",
                    "public_release.py", "mongo_backup.py", "install.py"):
        return None
    frame.f_trace_lines = False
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
            stage = line.removeprefix(b"Pandbox public operation stage: ")
            if stage != line and stage in STAGES:
                print("stage", stage.decode(), flush=True)
            if re.fullmatch(rb"location (?:prepared-update|systemd_pool|public_update|public_release|mongo_backup|install)\.py [0-9]{1,5} (?:ValueError|OSError|FileNotFoundError|Refusal|CalledProcessError|TimeoutExpired|TypeError|KeyError|AssertionError|AttributeError|RuntimeError|BusySlice|SystemctlError)", line):
                positions.append(line.decode())
        for position in positions[-25:]:
            print(position, flush=True)
    return result

def main():
    signed = read_signed(Path(sys.argv[1]), TAG, RECEIPT)
    print("Verified both archives and signed installer", flush=True)
    release_host.ASSET_LAUNCHER = TRACE + release_host.ASSET_LAUNCHER
    release_host.run = observe_command
    release_acceptance.restore(signed)
    print("Upgrade and restore completed", flush=True)

if __name__ == "__main__":
    try:
        main()
    except release_host.AcceptanceError as error:
        if error.code in {"host_engine", "archived_baseline", "installer", "update_restore", "loopback_assets",
                           "installer_default_preparation", "harness_github_resolver_unavailable"}:
            print("Acceptance stage", error.code)
        raise SystemExit("Acceptance did not pass") from None
    except Exception:
        raise SystemExit("Trial did not complete") from None
