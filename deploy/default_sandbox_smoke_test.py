import json
import re
import shlex
import subprocess
import unittest
from pathlib import Path

import default_sandbox_smoke as smoke

PLATFORM = "linux/arm64"
VERSIONS = {"claude": "2.1.337", "codex": "0.174.0", "github-cli": "2.106.1", "gitlab-cli": "1.135.0", "python": "3.15.2"}
DIGESTS = {tool: str(index) * 64 for index, tool in enumerate(sorted(VERSIONS), 1)}
OUTPUTS = {"codex": "codex-cli 0.174.0\n", "claude": "2.1.337 (Claude Code)\n", "glab": "glab 1.135.0 (cbd6f2a5)\n",
           "gh": "gh version 2.106.1 (2026-11-20)\nhttps://github.com/cli/cli/releases/tag/v2.106.1\n",
           "python3": "Python 3.15.2\n"}
# What PYTHON_PROBE prints against Python 3.15.2 (measured on its real install).
PYTHON_OUTPUT = "python 3.15\nvenv True\n"


def selections_lines(platform=PLATFORM, versions=VERSIONS):
    lines = [json.dumps({"platform": platform, "tool": tool, "version": version, "frozen_digest": DIGESTS[tool]})
             for tool, version in versions.items()]
    other = "linux/amd64" if platform == PLATFORM else PLATFORM
    lines += [json.dumps({"platform": other, "tool": "codex", "version": "9.9.9", "frozen_digest": "f" * 64})]
    return lines


def unit_rows(platform=PLATFORM, digests=DIGESTS):
    return [{"input": {"tool": tool, "version": VERSIONS[tool]}, "frozen_digest": digests[tool], "status": "ready",
             "published": {"install_key": "key-" + tool}} for tool in VERSIONS]


class FakeInstallation:
    """Default admitted on the shipped release; one sandbox; commands answered by argv."""

    def __init__(self, *, ready=VERSIONS, outputs=OUTPUTS, preparation=None, python=PYTHON_OUTPUT):
        self.ready, self.outputs, self.calls, self.executions = dict(ready), dict(outputs), [], {}
        self.python = python
        self.preparation = preparation or {"state": "ready", "stage": "ready"}
        self.deleted = False

    def __call__(self, method, path, body=None, headers=None):
        self.calls.append((method, path, body, headers))
        if (method, path) == ("GET", "/v1/environment-profiles/default"):
            return {"profile": {"id": "default", "revision": 3, "status": "ready",
                                "admission": {"state": "admitted", "release_id": "release-shipped"},
                                "ready": {"tools": [{"id": tool, "version": version} for tool, version in self.ready.items()]},
                                "preparation": self.preparation}}
        if (method, path) == ("POST", "/v1/sessions"):
            return {"session": {"id": "session-1", "status": "provisioning"}}
        if (method, path) == ("GET", "/v1/sessions/session-1"):
            return {"session": {"id": "session-1", "status": "deleted" if self.deleted else "ready", "ready_for_work": True}}
        if (method, path) == ("POST", "/v1/sessions/session-1/executions"):
            execution = f"execution-{len(self.executions) + 1}"
            self.executions[execution] = body["argv"]
            return {"execution": {"id": execution, "status": "running"}}
        match = re.fullmatch(r"/v1/executions/(execution-\d+)", path)
        if method == "GET" and match:
            return {"execution": {"id": match[1], "status": "succeeded", "exit_code": 0}}
        if (method, path) == ("DELETE", "/v1/sessions/session-1?force=true"):
            self.deleted = True
            return {}
        raise AssertionError(f"unexpected call {method} {path}")

    def stream(self, path):
        argv = self.executions[re.fullmatch(r"/v1/executions/(execution-\d+)/stream", path)[1]]
        if argv == smoke.WORKSPACE_PROBE:
            return smoke.WORKSPACE + "\n"
        if argv == smoke.PYTHON_PROBE:
            return self.python
        assert argv == smoke.version_command(argv[-1]), argv
        return self.outputs[argv[-1]]


class Engine:
    def __init__(self, rows):
        self.rows, self.calls = rows, []

    def docker(self, *args, timeout=30):
        self.calls.append(args)
        if args[0] == "ps":
            return subprocess.CompletedProcess(args, 0, "mongo-container\n", "")
        if args[:3] == ("exec", "mongo-container", "mongosh"):
            return subprocess.CompletedProcess(args, 0, json.dumps(self.rows), "")
        raise AssertionError(args)


def run(api, engine):
    lines = []
    passed = smoke.run(api, platform=PLATFORM, selections=smoke.shipped(selections_lines(), PLATFORM), engine=engine,
                       project="pandbox-ci-cold", log=lines.append, run_id="fixture", sleep=lambda _: None)
    return passed, [json.loads(line.removeprefix(smoke.PREFIX)) for line in lines]


class DefaultSandboxSmokeTest(unittest.TestCase):
    def test_a_default_sandbox_runs_the_shipped_versions_installed_from_the_bundled_inputs(self):
        api, engine = FakeInstallation(), Engine(unit_rows())
        passed, lines = run(api, engine)
        self.assertTrue(passed, lines)
        self.assertEqual(lines[-1]["result"], "pass")
        post = next(call for call in api.calls if call[:2] == ("POST", "/v1/sessions"))
        self.assertEqual(post[2], {"profile_id": "default", "profile_revision": 3, "release_id": "release-shipped", "capabilities": []})
        versions = {line["tool"]: line for line in lines if line.get("step") == "version"}
        self.assertEqual({tool: (line["command"], line["observed"]) for tool, line in versions.items()},
                         {"claude": ("claude", "2.1.337"), "codex": ("codex", "0.174.0"),
                          "github-cli": ("gh", "2.106.1"), "gitlab-cli": ("glab", "1.135.0"), "python": ("python3", "3.15.2")})
        python = next(line for line in lines if line.get("step") == "python")
        self.assertEqual(python, {"step": "python", "pip": "python 3.15", "venv": True, "status": "succeeded", "exit_code": 0})
        frozen = {line["tool"]: line for line in lines if line.get("step") == "frozen"}
        self.assertEqual({tool: line["stored_frozen_digest"] for tool, line in frozen.items()}, DIGESTS)
        self.assertEqual(list(api.executions.values()), [smoke.WORKSPACE_PROBE] + [smoke.version_command(command) for command in
                                                                                    ("claude", "codex", "gh", "glab", "python3")]
                         + [smoke.PYTHON_PROBE])
        self.assertIn(("DELETE", "/v1/sessions/session-1?force=true", None, None), api.calls)
        mongo = next(call for call in engine.calls if call[0] == "exec")
        self.assertIn("'input.platform': \"linux/arm64\"", mongo[-1])
        self.assertNotIn("https://", json.dumps(lines), "command output beyond the parsed version reached the log")

    def test_a_failed_background_lookup_is_reported_and_does_not_fail_the_proof(self):
        failing = {"state": "retry_wait", "stage": "resolving_versions", "reason_code": "subprocess_failed",
                   "attempt": 2, "source": "mise versions", "reason": "https://api.github.com/private-detail"}
        passed, lines = run(FakeInstallation(preparation=failing), Engine(unit_rows()))
        self.assertTrue(passed, lines)
        background = next(line for line in lines if line.get("step") == "background_preparation")
        self.assertEqual(background, {"step": "background_preparation", "state": "retry_wait", "stage": "resolving_versions",
                                      "reason_code": "subprocess_failed", "attempt": 2, "source": "mise versions"})

    def test_each_difference_from_the_shipped_selection_fails_its_step(self):
        newer = dict(VERSIONS, codex="0.175.0")
        cases = (
            ("admission", FakeInstallation(ready=newer), unit_rows()),
            ("version", FakeInstallation(outputs=dict(OUTPUTS, gh="gh version 2.107.0 (2026-12-01)\n")), unit_rows()),
            ("version", FakeInstallation(outputs=dict(OUTPUTS, glab="")), unit_rows()),
            ("version", FakeInstallation(outputs=dict(OUTPUTS, python3="Python 3.14.9\n")), unit_rows()),
            ("python", FakeInstallation(python="python 3.14\nvenv True\n"), unit_rows()),
            ("python", FakeInstallation(python="venv True\n"), unit_rows()),
            ("python", FakeInstallation(python="python 3.15\nvenv False\n"), unit_rows()),
            ("python", FakeInstallation(python="python 3.15\n"), unit_rows()),
            ("frozen", FakeInstallation(), unit_rows(digests=dict(DIGESTS, codex="e" * 64))),
            ("frozen", FakeInstallation(), unit_rows()[1:]),
            ("frozen", FakeInstallation(), unit_rows() + unit_rows()[:1]),
            ("frozen", FakeInstallation(), [dict(row, status="queued") for row in unit_rows()]),
        )
        for step, api, rows in cases:
            with self.subTest(step=step, rows=len(rows)):
                passed, lines = run(api, Engine(rows))
                self.assertFalse(passed)
                self.assertEqual((lines[-1]["result"], lines[-1]["step"]), ("fail", step))

    def test_the_selections_must_cover_default_once_for_the_platform(self):
        self.assertEqual(set(smoke.shipped(selections_lines(), PLATFORM)), set(VERSIONS))
        missing = {tool: version for tool, version in VERSIONS.items() if tool != "gitlab-cli"}
        for lines in (selections_lines(versions=missing), selections_lines() + selections_lines()[:1],
                      [line.replace(DIGESTS["codex"], "sha256:" + DIGESTS["codex"]) for line in selections_lines()]):
            with self.assertRaises(smoke.SmokeFailure) as failed:
                smoke.shipped(lines, PLATFORM)
            self.assertEqual(failed.exception.step, "selections")

    def test_the_versions_are_read_from_the_first_line_only(self):
        self.assertEqual(smoke.version_of(OUTPUTS["gh"]), "2.106.1")
        self.assertEqual(smoke.version_of("codex-cli 0.175.0-alpha.2\n"), "0.175.0-alpha.2")
        self.assertIsNone(smoke.version_of("command not found\n1.2.3\n"))
        self.assertIsNone(smoke.version_of(""))

    def test_the_hosted_cold_pull_job_opens_the_default_sandbox_with_this_trees_selections(self):
        workflow = Path(__file__).resolve().parents[1] / ".github/workflows/ci.yml"
        job = workflow.read_text().split("\n  service-cold-pull:\n", 1)[1]
        digests = re.search(r"^ +go run \./cmd/pandbox-default-pins digests >(\S+)$", job, re.MULTILINE)
        command = re.search(r"^ +sudo python3 -B (deploy/default_sandbox_smoke\.py .*?)\\\n +(--selections .*?)$", job,
                            re.MULTILINE | re.DOTALL)
        argv = shlex.split(command[1] + " " + command[2])
        options = dict(zip(argv[1::2], argv[2::2]))
        self.assertEqual(options["--platform"], "$PLATFORM")
        self.assertEqual(options["--project"], "$PROJECT")
        self.assertEqual(options["--selections"], digests[1].strip('"'))
        self.assertIn("PLATFORM: ${{ matrix.platform }}", job)
        # The denial is asserted before the Default sandbox opens.
        self.assertLess(job.index("<<<\"$denied\""), job.index("deploy/default_sandbox_smoke.py"))


if __name__ == "__main__":
    unittest.main()
