#!/usr/bin/env python3
"""A sandbox on Default runs the tool versions shipped with this release.

For the clean-install proof with api.github.com denied: after the installer
has waited for Default, open a sandbox on Default through the public API,
check that its workspace is usable, run `codex --version`, `claude --version`,
`glab --version`, `gh --version` and `python3 --version` inside it, and
compare each version with the selection shipped for this platform. Check that
`pip` belongs to that Python and that `python3 -m venv` makes a working
virtual environment. Then read the installation's tool
units and compare each stored frozen digest with the digest of the bundled
frozen input, because a version command alone would not notice live bytes.

--selections is the output of `pandbox-default-pins digests` for this tree:
one JSON object per line with platform, tool, version and frozen_digest (the
hex SHA-256 a Worker stores for the frozen input of a unit).

Output is one JSON object per line, prefixed with "default-sandbox-smoke:",
with allowlisted fields only: no command output beyond the parsed version.
The last line has "result": "pass" or "fail"; a failure names its step.

For disposable installations only, like service_profile_smoke.
"""

import argparse
import json
import re
import sys
import time
import uuid

from service_profile_smoke import API, DockerEngine, SmokeFailure, run_command, session_cookie, wait

PREFIX = "default-sandbox-smoke:"
# Default's tools and the command each one puts on the workspace PATH.
COMMANDS = {"codex": "codex", "claude": "claude", "gitlab-cli": "glab", "github-cli": "gh", "python": "python3"}
VERSION = re.compile(r"\b(\d+\.\d+\.\d+(?:-[0-9A-Za-z.]+)?)\b")
WORKSPACE = "/workspace/repo"
WORKSPACE_PROBE = ["/bin/bash", "-ceu", "probe=.pandbox-default-smoke; printf ok >\"$probe\"; "
                   "test \"$(cat \"$probe\")\" = ok; rm \"$probe\"; pwd"]
# pip on the PATH, then a virtual environment made by python3 that runs its own
# interpreter. Prints pip's "(python X.Y)" and the venv marker only.
PYTHON_PROBE = ["/bin/sh", "-ceu", 'pip --version | sed -n "s/.*(\\(python [0-9.]*\\))$/\\1/p"; '
                'd=$(mktemp -d); python3 -m venv "$d/venv"; '
                '"$d/venv/bin/python" -c "import sys; print(\'venv\', sys.prefix != sys.base_prefix)"; rm -rf "$d"']
DATABASE = "pandbox"
# The unit rows of one platform, projected to the fields compared here.
UNITS = ("print(JSON.stringify(db.getSiblingDB({database}).tool_units.find("
         "{{'input.platform': {platform}}}, {{_id: 0, 'input.tool': 1, 'input.version': 1, frozen_digest: 1, status: 1, "
         "'published.install_key': 1}}).toArray()))")


def shipped(lines, platform):
    """The shipped selection of each Default tool for this platform."""
    selections = {}
    for line in lines:
        if not line.strip():
            continue
        item = json.loads(line)
        if item.get("platform") != platform:
            continue
        if (item.get("tool") not in COMMANDS or item["tool"] in selections
                or not isinstance(item.get("version"), str) or not re.fullmatch(r"[0-9a-f]{64}", item.get("frozen_digest") or "")):
            raise SmokeFailure("selections", "the shipped selections are not one per Default tool", tool=item.get("tool"))
        selections[item["tool"]] = {"version": item["version"], "frozen_digest": item["frozen_digest"]}
    if set(selections) != set(COMMANDS):
        raise SmokeFailure("selections", "the shipped selections do not cover Default", platform=platform,
                           tools=sorted(selections))
    return selections


def version_command(command):
    """`<command> --version` through the workspace shell, which resolves the tool on the sandbox's PATH."""
    return ["/bin/sh", "-ceu", 'exec "$0" --version 2>&1', command]


def version_of(output):
    first = output.strip().splitlines()[0] if output.strip() else ""
    match = VERSION.search(first)
    return match[1] if match else None


def mongo_container(engine, project):
    listed = engine.docker("ps", "--no-trunc", "--filter", f"label=com.docker.compose.project={project}",
                           "--filter", "label=com.docker.compose.service=mongo", "--format", "{{.ID}}")
    ids = listed.stdout.split() if listed.returncode == 0 else []
    if len(ids) != 1:
        raise SmokeFailure("units", "the installation's MongoDB container is missing or ambiguous", project=project)
    return ids[0]


def stored_units(engine, project, platform):
    expression = UNITS.format(database=json.dumps(DATABASE), platform=json.dumps(platform))
    result = engine.docker("exec", mongo_container(engine, project), "mongosh", "--quiet", "--norc", "--eval", expression,
                           timeout=30)
    try:
        rows = json.loads(result.stdout) if result.returncode == 0 else None
    except ValueError:
        rows = None
    if not isinstance(rows, list):
        raise SmokeFailure("units", "the installation's tool units could not be read")
    return rows


def run(api, *, platform, selections, engine, project, log=print, run_id=None, clock=time.monotonic, sleep=time.sleep,
        deadline=None, admission_budget=120, sandbox_budget=180, command_budget=45):
    started = clock()
    created = {}
    run_id = run_id or uuid.uuid4().hex[:12]
    emit_line = lambda **fields: log(PREFIX + json.dumps(fields, sort_keys=True, separators=(",", ":")))
    try:
        profile = wait("admission", admission_budget, 2,
                       lambda: api("GET", "/v1/environment-profiles/default")["profile"],
                       lambda p: (p.get("admission") or {}).get("state") == "admitted",
                       lambda p: p.get("status") == "failed" or (p.get("admission") or {}).get("state") == "rejected",
                       clock, sleep, until=deadline)
        ready = {item.get("id"): item.get("version") for item in (profile.get("ready") or {}).get("tools") or []}
        expected = {tool: item["version"] for tool, item in selections.items()}
        if ready != expected:
            raise SmokeFailure("admission", "Default's admitted release is not the shipped selection", ready=ready,
                               expected=expected)
        emit_line(step="admitted", release=profile["admission"].get("release_id"), tools=ready,
                  seconds=round(clock() - started))

        session = api("POST", "/v1/sessions", {"profile_id": profile["id"], "profile_revision": profile["revision"],
                                               "release_id": profile["admission"]["release_id"], "capabilities": []},
                      {"Idempotency-Key": "default-sandbox-smoke-" + run_id})["session"]
        created["session"] = session["id"]
        session = wait("sandbox", sandbox_budget, 1, lambda: api("GET", f"/v1/sessions/{created['session']}")["session"],
                       lambda s: s.get("status") == "ready" and s.get("ready_for_work") is True,
                       lambda s: s.get("status") == "failed", clock, sleep, until=deadline)
        emit_line(step="sandbox", session=session["id"], ready_after_seconds=round(clock() - started))

        execution, output = run_command(api, session["id"], WORKSPACE_PROBE, "workspace",
                                        f"default-sandbox-smoke-workspace-{run_id}", command_budget, clock, sleep, deadline)
        if execution.get("status") != "succeeded" or execution.get("exit_code") != 0 or output.strip() != WORKSPACE:
            raise SmokeFailure("workspace", "the workspace is not usable",
                               execution={key: execution.get(key) for key in ("status", "exit_code")})
        emit_line(step="workspace", working_dir=WORKSPACE, writable=True)

        for tool in sorted(COMMANDS):
            command = COMMANDS[tool]
            execution, output = run_command(api, session["id"], version_command(command), "version",
                                            f"default-sandbox-smoke-{command}-{run_id}", command_budget, clock, sleep, deadline)
            observed = version_of(output)
            line = {"tool": tool, "command": command, "expected": expected[tool], "observed": observed,
                    "status": execution.get("status"), "exit_code": execution.get("exit_code")}
            if execution.get("status") != "succeeded" or execution.get("exit_code") != 0 or observed != expected[tool]:
                raise SmokeFailure("version", f"{command} --version differs from the shipped selection", **line)
            emit_line(step="version", **line)

        execution, output = run_command(api, session["id"], PYTHON_PROBE, "python",
                                        f"default-sandbox-smoke-python-{run_id}", command_budget, clock, sleep, deadline)
        minor = ".".join(expected["python"].split(".")[:2])
        observed = output.strip().splitlines()
        line = {"pip": observed[0][:40] if observed else None, "venv": observed[1:] == ["venv True"],
                "status": execution.get("status"), "exit_code": execution.get("exit_code")}
        if execution.get("status") != "succeeded" or execution.get("exit_code") != 0 or line["pip"] != "python " + minor or not line["venv"]:
            raise SmokeFailure("python", "pip or python3 -m venv does not work with the shipped Python", **line)
        emit_line(step="python", **line)

        rows = stored_units(engine, project, platform)
        for tool in sorted(COMMANDS):
            matches = [row for row in rows if (row.get("input") or {}).get("tool") == tool
                       and (row.get("input") or {}).get("version") == expected[tool]]
            line = {"tool": tool, "version": expected[tool], "units": len(matches),
                    "bundled_frozen_digest": selections[tool]["frozen_digest"]}
            if len(matches) != 1:
                raise SmokeFailure("frozen", "no single unit holds the shipped selection", **line)
            unit = matches[0]
            line.update(stored_frozen_digest=unit.get("frozen_digest"), status=unit.get("status"),
                        published=bool((unit.get("published") or {}).get("install_key")))
            if unit.get("frozen_digest") != selections[tool]["frozen_digest"] or unit.get("status") != "ready" or not line["published"]:
                raise SmokeFailure("frozen", "the unit was not installed from the bundled frozen input", **line)
            emit_line(step="frozen", **line)

        # Background discovery may look up newer versions after the first
        # install; with api.github.com denied the GitHub CLI lookup fails. That
        # is allowed and reported, never a failure of this proof.
        preparation = api("GET", "/v1/environment-profiles/default")["profile"].get("preparation") or {}
        emit_line(step="background_preparation", **{key: preparation.get(key) if not isinstance(preparation.get(key), str)
                                                    else preparation[key][:80]
                                                    for key in ("state", "stage", "reason_code", "attempt", "source")})

        api("DELETE", f"/v1/sessions/{session['id']}?force=true")
        wait("teardown", 60, 1, lambda: api("GET", f"/v1/sessions/{session['id']}")["session"],
             lambda s: s.get("status") == "deleted", None, clock, sleep, until=deadline)
    except SmokeFailure as failure:
        evidence = {key: value for key, value in failure.evidence.items() if key != "state"}
        state = failure.evidence.get("state")
        if isinstance(state, dict):
            evidence["state"] = {key: state.get(key) for key in ("id", "status", "ready_for_work")}
            if "admission" in state:
                evidence["state"]["admission"] = (state.get("admission") or {}).get("state")
        emit_line(result="fail", step=failure.step, detail=failure.detail, seconds=round(clock() - started), **created,
                  **evidence)
        return False
    emit_line(result="pass", platform=platform, seconds=round(clock() - started), **created)
    return True


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("--base-url", required=True)
    parser.add_argument("--cookie-jar", required=True, help="curl cookie jar of a signed-in owner")
    parser.add_argument("--platform", required=True, choices=("linux/amd64", "linux/arm64"))
    parser.add_argument("--selections", required=True, help="output of `pandbox-default-pins digests` for this tree")
    parser.add_argument("--project", required=True, help="the installation's Compose project, for its tool units")
    parser.add_argument("--docker-context", help="the docker context of the Engine to read (default: the ambient one)")
    args = parser.parse_args(argv)
    try:
        with open(args.selections, encoding="utf-8") as handle:
            selections = shipped(handle, args.platform)
        api = API(args.base_url, session_cookie(args.cookie_jar, args.base_url))
    except (SmokeFailure, OSError, ValueError) as failure:
        step = getattr(failure, "step", "arguments")
        print(PREFIX + json.dumps({"result": "fail", "step": step, "detail": getattr(failure, "detail", type(failure).__name__)}))
        return 1
    passed = run(api, platform=args.platform, selections=selections, engine=DockerEngine(context=args.docker_context),
                 project=args.project, log=lambda line: print(line, flush=True))
    return 0 if passed else 1


if __name__ == "__main__":
    sys.exit(main())
