import base64
import http.server
import io
import json
import re
import shlex
import subprocess
import tempfile
import threading
import unittest
from contextlib import contextmanager
from pathlib import Path

import service_profile_smoke as smoke

IMAGE = "docker.io/library/mongo@sha256:" + "1" * 64


class FakeInstallation:
    """The API responses of one installation, advanced by each read."""

    def __init__(self, *, admission=("waiting", "admitted"), session=("provisioning", "ready"), execution="succeeded",
                 exit_code=0, answer='{"mongodb_version":"7.0.29"}\n', image=IMAGE, profile_status="preparing", images=None):
        self.admission, self.sessions, self.execution = list(admission), list(session), execution
        self.exit_code, self.answer, self.image, self.profile_status = exit_code, answer, image, profile_status
        # images, when given, is the Worker's image state at each profile read.
        self.images = None if images is None else list(images)
        self.calls, self.deleted, self.available_at = [], False, None

    def profile(self):
        state = self.admission.pop(0) if len(self.admission) > 1 else self.admission[0]
        image_state = "pulling" if state == "waiting" else "available"
        if self.images is not None:
            image_state = self.images.pop(0) if len(self.images) > 1 else self.images[0]
        if image_state == "available" and self.available_at is None:
            self.available_at = len(self.calls) - 1  # the index of the read that returned it
        images = [{"id": "mongo", "version": "7.0.29", "image": self.image, "state": image_state}]
        profile = {"id": "profile-1", "revision": 1, "status": self.profile_status, "admission": {"state": state},
                   "service_images": images}
        if state == "admitted":
            profile.update(status="ready", admission={"state": "admitted", "release_id": "release-1"},
                           ready={"services": [{"id": "mongo", "version": "7.0.29", "image": self.image, "mongo_mode": "standalone"}]})
        return profile

    def __call__(self, method, path, body=None, headers=None):
        self.calls.append((method, path, body, headers))
        if (method, path) == ("GET", "/v1/environment-profiles/default"):
            return {"profile": {"ready": {"tools": [{"id": "github-cli", "version": "2.83.0"}]}}}
        if (method, path) in {("POST", "/v1/environment-profiles"), ("GET", "/v1/environment-profiles/profile-1")}:
            return {"profile": self.profile()}
        if (method, path) == ("POST", "/v1/sessions"):
            return {"session": {"id": "session-1", "status": "provisioning"}}
        if (method, path) == ("GET", "/v1/sessions/session-1"):
            if self.deleted:
                return {"session": {"id": "session-1", "status": "deleted"}}
            status = self.sessions.pop(0) if len(self.sessions) > 1 else self.sessions[0]
            return {"session": {"id": "session-1", "status": status, "ready_for_work": status == "ready"}}
        if (method, path) == ("POST", "/v1/sessions/session-1/executions"):
            return {"execution": {"id": "execution-1", "status": "running"}}
        if (method, path) == ("GET", "/v1/executions/execution-1"):
            return {"execution": {"id": "execution-1", "status": self.execution, "exit_code": self.exit_code}}
        if (method, path) == ("DELETE", "/v1/sessions/session-1?force=true"):
            self.deleted = True
            return {}
        if (method, path) == ("DELETE", "/v1/environment-profiles/profile-1"):
            return {}
        raise AssertionError(f"unexpected call {method} {path}")

    def stream(self, path):
        assert path == "/v1/executions/execution-1/stream"
        return self.answer


class Clock:
    def __init__(self):
        self.now = 0.0

    def __call__(self):
        return self.now

    def sleep(self, seconds):
        self.now += seconds


def advance(sequence):
    """The next value of a sequence that repeats its last value."""
    return sequence.pop(0) if len(sequence) > 1 else sequence[0]


class Engine:
    """The Engine as the helper reads it; records each read with the number of API calls made before it."""

    def __init__(self, installation, images=("present",), credentials=("/state/worker/docker-config", []),
                 workspaces=(["w" * 64],)):
        self.installation, self.images, self.credentials = installation, list(images), credentials
        self.workspace_lists, self.asked = list(workspaces), []

    def image(self, image):
        self.asked.append(("image", image, len(self.installation.calls)))
        state = advance(self.images)
        if isinstance(state, Exception):
            raise state
        return state

    def worker_credentials(self, project):
        self.asked.append(("credentials", project, len(self.installation.calls)))
        if isinstance(self.credentials, Exception):
            raise self.credentials
        return self.credentials

    def workspaces(self, session):
        self.asked.append(("workspaces", session, len(self.installation.calls)))
        return list(advance(self.workspace_lists))


class Unread:
    def image(self, image):
        raise AssertionError("the Engine was read")

    worker_credentials = workspaces = image


def docker_fake(outcomes):
    """A subprocess.run for DockerEngine: each call takes the next (returncode, stdout, stderr) or exception."""
    calls = []

    def docker(argv, **options):
        calls.append((argv, options))
        outcome = advance(outcomes)
        if isinstance(outcome, BaseException):
            raise outcome
        return subprocess.CompletedProcess(argv, *outcome)
    return docker, calls


def run(installation, **options):
    lines, clock = [], Clock()
    passed = smoke.run(installation, version="7.0.29", log=lines.append, clock=clock, sleep=clock.sleep, **({"tool": "github-cli"} | options))
    return passed, [json.loads(line[len(smoke.PREFIX):]) for line in lines]


class ServiceProfileSmokeTest(unittest.TestCase):
    def test_the_user_path_creates_admits_opens_queries_and_cleans_up(self):
        installation = FakeInstallation(admission=("waiting", "waiting", "admitted"))
        passed, lines = run(installation, expect_image=IMAGE)
        self.assertTrue(passed, lines)
        self.assertEqual([line.get("step", line.get("result")) for line in lines],
                         ["service_images", "service_images", "admitted", "sandbox", "query", "pass"])
        self.assertEqual(lines[0]["images"], [{"id": "mongo", "state": "pulling"}])
        self.assertEqual(lines[-1], {"result": "pass", "service": "mongo", "version": "7.0.29", "profile": "profile-1",
                                     "session": "session-1", "seconds": lines[-1]["seconds"]})
        created = next(call for call in installation.calls if call[:2] == ("POST", "/v1/environment-profiles"))[2]
        self.assertEqual(created["definition"], {"tools": [{"id": "github-cli", "selector": {"kind": "exact", "version": "2.83.0"}}],
                                                 "services": [{"id": "mongo", "selector": {"kind": "exact", "version": "7.0.29"}, "mongo_mode": "standalone"}]})
        session = next(call for call in installation.calls if call[:2] == ("POST", "/v1/sessions"))
        self.assertEqual(session[2], {"profile_id": "profile-1", "profile_revision": 1, "release_id": "release-1", "capabilities": []})
        self.assertEqual(session[3], {"Idempotency-Key": "service-profile-smoke-profile-1"})
        query = next(call for call in installation.calls if call[:2] == ("POST", "/v1/sessions/session-1/executions"))[2]
        self.assertEqual(query["argv"][0::3], ["/usr/local/bin/node", "7.0.29"])
        self.assertEqual(query["argv"][2], smoke.QUERY_PROGRAMS["mongo"].read_text())
        self.assertEqual(query["working_dir"], "/workspace/repo")
        self.assertEqual(installation.calls[-1], ("DELETE", "/v1/environment-profiles/profile-1", {"expected_revision": 1}, None))

    def test_each_failure_names_its_step_and_what_it_created(self):
        cases = {
            "rejected profile": (FakeInstallation(admission=("waiting", "rejected")), {}, "admission", {"profile": "profile-1"}),
            "admission never arrives": (FakeInstallation(admission=("waiting",)), {}, "admission", {"profile": "profile-1"}),
            "another frozen image": (FakeInstallation(image="docker.io/library/mongo@sha256:" + "2" * 64), {"expect_image": IMAGE},
                                     "admission", {"profile": "profile-1"}),
            "sandbox fails": (FakeInstallation(session=("provisioning", "failed")), {}, "sandbox", {"session": "session-1"}),
            "sandbox never ready": (FakeInstallation(session=("provisioning",)), {}, "sandbox", {"session": "session-1"}),
            "query exits nonzero": (FakeInstallation(execution="failed", exit_code=2, answer=""), {}, "query", {"session": "session-1"}),
            "another version answers": (FakeInstallation(exit_code=0, answer='{"mongodb_version":"8.0.29"}\n'), {}, "query", {"session": "session-1"}),
            "no answer": (FakeInstallation(answer=""), {}, "query", {"session": "session-1"}),
        }
        for name, (installation, options, step, created) in cases.items():
            with self.subTest(name):
                passed, lines = run(installation, **options)
                self.assertFalse(passed)
                self.assertEqual((lines[-1]["result"], lines[-1]["step"]), ("fail", step), lines[-1])
                for key, value in created.items():
                    self.assertEqual(lines[-1][key], value)
                self.assertFalse(any(call[0] == "DELETE" for call in installation.calls), "a failed run keeps its evidence")

    def test_await_worker_image_opens_the_sandbox_only_after_the_worker_and_the_engine_hold_the_image(self):
        installation = FakeInstallation(admission=("waiting", "admitted"), images=("pulling", "pulling", "waiting", "pulling", "available"))
        engine = Engine(installation)
        passed, lines = run(installation, expect_image=IMAGE, await_worker_image=True, engine=engine)
        self.assertTrue(passed, lines)
        self.assertEqual([line.get("step", line.get("result")) for line in lines],
                         ["service_images", "admitted", "service_images", "service_images", "service_images", "worker_image",
                          "sandbox", "query", "pass"])
        self.assertEqual(lines[5], {"step": "worker_image", "image": IMAGE, "state": "available", "engine": "present",
                                    "before_sandbox": True, "seconds": lines[5]["seconds"]})
        session = next(index for index, call in enumerate(installation.calls) if call[:2] == ("POST", "/v1/sessions"))
        self.assertEqual(len(engine.asked), 1)
        kind, image, asked_at = engine.asked[0]
        self.assertEqual((kind, image), ("image", IMAGE))
        self.assertLess(installation.available_at, asked_at)
        self.assertLessEqual(asked_at, session, "the Engine was read after the session was requested")

    def test_await_worker_image_failures_open_no_sandbox(self):
        cases = {
            "blocked": (FakeInstallation(admission=("admitted",), images=("pulling", "blocked")), True, "reached a failed state"),
            "never available": (FakeInstallation(admission=("admitted",), images=("pulling", "waiting")), True, "did not finish within 300 s"),
            "another image available": (FakeInstallation(admission=("admitted",), images=("available",)), True, "did not finish within 300 s"),
            "engine does not hold it": (FakeInstallation(admission=("admitted",), images=("available",)), False,
                                        "the Worker reported the image available, but the Engine does not hold it"),
        }
        for name, (installation, holds, detail) in cases.items():
            with self.subTest(name):
                if name == "another image available":
                    real = installation.profile
                    installation.profile = lambda: {**real(), "service_images": [{"id": "mongo", "image": IMAGE[:-1] + "2", "state": "available"}]}
                engine = Engine(installation, images=("present" if holds else "absent",))
                passed, lines = run(installation, await_worker_image=True, engine=engine)
                self.assertFalse(passed)
                self.assertEqual((lines[-1]["result"], lines[-1]["step"], lines[-1]["profile"]), ("fail", "worker_image", "profile-1"), lines[-1])
                self.assertEqual(lines[-1]["detail"], detail)
                self.assertNotIn("session", lines[-1])
                self.assertFalse(any(call[:2] == ("POST", "/v1/sessions") for call in installation.calls), "a sandbox was opened")
                self.assertEqual(len(engine.asked), 0 if holds else 1)

    def test_confirm_worker_image_keeps_the_user_path_first_and_then_waits_for_the_worker(self):
        # The Worker reports the image only after the sandbox ran it.
        installation = FakeInstallation(admission=("admitted",), images=("pulling", "pulling", "pulling", "waiting", "available"))
        engine = Engine(installation)
        passed, lines = run(installation, expect_image=IMAGE, confirm_worker_image=True, engine=engine)
        self.assertTrue(passed, lines)
        self.assertEqual([line.get("step", line.get("result")) for line in lines],
                         ["service_images", "admitted", "sandbox", "query", "service_images", "service_images", "worker_image", "pass"])
        self.assertEqual(lines[6], {"step": "worker_image", "image": IMAGE, "state": "available", "engine": "present",
                                    "before_sandbox": False, "seconds": lines[6]["seconds"]})
        session = next(index for index, call in enumerate(installation.calls) if call[:2] == ("POST", "/v1/sessions"))
        query = next(index for index, call in enumerate(installation.calls) if call[:2] == ("POST", "/v1/sessions/session-1/executions"))
        teardown = next(index for index, call in enumerate(installation.calls) if call[0] == "DELETE")
        self.assertLess(session, installation.available_at, "the sandbox waited for the Worker")
        self.assertEqual(len(engine.asked), 1)
        self.assertLess(query, engine.asked[0][2])
        self.assertLessEqual(engine.asked[0][2], teardown, "the Engine was read after the teardown")
        self.assertEqual(installation.calls[-1][:2], ("DELETE", "/v1/environment-profiles/profile-1"))

    def test_confirm_worker_image_failures_keep_the_sandbox_and_the_profile(self):
        cases = {
            "blocked": (("pulling", "blocked"), True, "reached a failed state"),
            "never available": (("pulling", "waiting"), True, "did not finish within 300 s"),
            "engine does not hold it": (("available",), False, "the Worker reported the image available, but the Engine does not hold it"),
        }
        for name, (images, holds, detail) in cases.items():
            with self.subTest(name):
                installation = FakeInstallation(admission=("admitted",), images=images)
                engine = Engine(installation, images=("present" if holds else "absent",))
                passed, lines = run(installation, confirm_worker_image=True, engine=engine)
                self.assertFalse(passed)
                self.assertEqual((lines[-1]["result"], lines[-1]["step"], lines[-1]["profile"], lines[-1]["session"]),
                                 ("fail", "worker_image", "profile-1", "session-1"), lines[-1])
                self.assertEqual(lines[-1]["detail"], detail)
                self.assertIn("query", [line.get("step") for line in lines], "the user path ran first")
                self.assertFalse(any(call[0] == "DELETE" for call in installation.calls), "a failed run keeps its evidence")
                self.assertEqual(len(engine.asked), 0 if holds else 1)

    def test_await_and_confirm_together_wait_once_before_the_sandbox(self):
        installation = FakeInstallation(admission=("admitted",), images=("pulling", "available"))
        engine = Engine(installation)
        passed, lines = run(installation, await_worker_image=True, confirm_worker_image=True, engine=engine)
        self.assertTrue(passed, lines)
        self.assertEqual([line["before_sandbox"] for line in lines if line.get("step") == "worker_image"], [True])
        self.assertEqual(len(engine.asked), 1)

    def test_without_await_worker_image_the_engine_is_not_read(self):
        passed, lines = run(FakeInstallation(), engine=Unread())
        self.assertTrue(passed, lines)
        self.assertNotIn("worker_image", [line.get("step") for line in lines])

    def test_the_engine_tells_a_confirmed_absence_from_an_engine_it_could_not_read(self):
        digest = "sha256:" + "a" * 64
        cases = {
            "present": ((0, digest + "\n", ""), "present"),
            "no such image": ((1, "", f"Error response from daemon: No such image: {IMAGE}\n"), "absent"),
            "no such object": ((1, "", f"Error: No such object: {IMAGE}\n"), "absent"),
            "daemon down": ((1, "", "Cannot connect to the Docker daemon at unix:///var/lib/x/engine.sock. Is the docker daemon running?\n"), None),
            "permission denied": ((1, "", "permission denied while trying to connect to the Docker daemon socket\n"), None),
            "context missing": ((1, "", "context \"pandbox-release-acceptance\": context not found\n"), None),
            "exit 0 without an ID": ((0, "", ""), None),
            "not-found text on success": ((0, "", "No such image"), None),
            "silent failure": ((1, "", ""), None),
            "docker missing": (FileNotFoundError("docker"), None),
            "docker hangs": (subprocess.TimeoutExpired("docker", 30), None),
        }
        for name, (outcome, expected) in cases.items():
            with self.subTest(name):
                docker, calls = docker_fake([outcome])
                engine = smoke.DockerEngine(run=docker)
                if expected:
                    self.assertEqual(engine.image(IMAGE), expected)
                else:
                    with self.assertRaises(smoke.SmokeFailure) as failure:
                        engine.image(IMAGE)
                    self.assertEqual(failure.exception.step, "engine")
                self.assertEqual(calls[0][0], ["docker", "image", "inspect", "--format", "{{.Id}}", IMAGE])
                self.assertEqual(calls[0][1]["timeout"], 30)

    def test_the_engine_is_the_selected_context_with_its_environment(self):
        docker, calls = docker_fake([(0, "sha256:" + "a" * 64, "")])
        environment = {"DOCKER_CONFIG": "/work/docker-config", "PATH": "/usr/bin"}
        smoke.DockerEngine(context="pandbox-release-acceptance", env=environment, run=docker).image(IMAGE)
        self.assertEqual(calls[0][0][:3], ["docker", "--context", "pandbox-release-acceptance"])
        self.assertIs(calls[0][1]["env"], environment)
        docker, calls = docker_fake([(0, "sha256:" + "a" * 64, "")])
        smoke.DockerEngine(run=docker).image(IMAGE)
        self.assertEqual(calls[0][0][:2], ["docker", "image"])
        self.assertIsNone(calls[0][1]["env"])

    def test_the_workers_credentials_directory_is_its_one_read_only_bind(self):
        worker = "c" * 64
        with tempfile.TemporaryDirectory() as directory:
            source = Path(directory, "docker-config")
            source.mkdir()
            mount = {"Type": "bind", "Source": str(source), "Destination": smoke.WORKER_CREDENTIALS, "RW": False}
            other = {"Type": "volume", "Source": "/var/lib/docker/volumes/x", "Destination": "/var/lib/pandbox", "RW": True}
            docker, calls = docker_fake([(0, worker + "\n", ""), (0, json.dumps([other, mount]), "")])
            self.assertEqual(smoke.DockerEngine(run=docker).worker_credentials("pandbox-proof"), (str(source), []))
            self.assertEqual(calls[0][0], ["docker", "ps", "--no-trunc", "--filter", "label=com.docker.compose.project=pandbox-proof",
                                           "--filter", "label=com.docker.compose.service=tool-worker", "--format", "{{.ID}}"])
            self.assertEqual(calls[1][0], ["docker", "container", "inspect", "--format", "{{json .Mounts}}", worker])
            Path(source, "config.json").write_text("{}")
            docker, _ = docker_fake([(0, worker, ""), (0, json.dumps([mount]), "")])
            self.assertEqual(smoke.DockerEngine(run=docker).worker_credentials("pandbox-proof"), (str(source), ["config.json"]))
            refused = {
                "no Worker": [(0, "", "")],
                "two Workers": [(0, worker + "\n" + "d" * 64, "")],
                "ps failed": [(1, worker, "Cannot connect to the Docker daemon")],
                "writable": [(0, worker, ""), (0, json.dumps([mount | {"RW": True}]), "")],
                "a volume": [(0, worker, ""), (0, json.dumps([mount | {"Type": "volume"}]), "")],
                "not mounted": [(0, worker, ""), (0, json.dumps([other]), "")],
                "inspect failed": [(0, worker, ""), (1, "", "No such container")],
                "unreadable directory": [(0, worker, ""), (0, json.dumps([mount | {"Source": str(Path(directory, "missing"))}]), "")],
            }
            for name, outcomes in refused.items():
                with self.subTest(name):
                    docker, _ = docker_fake(outcomes)
                    with self.assertRaises(smoke.SmokeFailure) as failure:
                        smoke.DockerEngine(run=docker).worker_credentials("pandbox-proof")
                    self.assertEqual(failure.exception.step, "engine")

    def test_a_cold_proof_reads_the_engine_before_the_profile_and_before_the_sandbox(self):
        installation = FakeInstallation(admission=("waiting", "admitted"), images=("pulling", "pulling", "available"))
        engine = Engine(installation, images=("absent", "present"))
        passed, lines = run(installation, tool=None, expect_image=IMAGE, await_worker_image=True, engine=engine, cold_project="pandbox-proof")
        self.assertTrue(passed, lines)
        self.assertEqual([line.get("step", line.get("result")) for line in lines][:3], ["worker_credentials", "cold", "service_images"])
        self.assertEqual(lines[0], {"step": "worker_credentials", "directory": "/state/worker/docker-config", "entries": 0})
        self.assertEqual(lines[1], {"step": "cold", "image": IMAGE, "engine": "absent", "seconds": 0})
        profile = next(index for index, call in enumerate(installation.calls) if call[:2] == ("POST", "/v1/environment-profiles"))
        session = next(index for index, call in enumerate(installation.calls) if call[:2] == ("POST", "/v1/sessions"))
        self.assertEqual(engine.asked[:2], [("credentials", "pandbox-proof", 0), ("image", IMAGE, 0)])
        self.assertEqual(profile, 0, "the profile came after both Engine reads")
        kind, image, asked_at = engine.asked[2]
        self.assertEqual((kind, image), ("image", IMAGE))
        self.assertLess(installation.available_at, asked_at)
        self.assertLessEqual(asked_at, session)
        created = installation.calls[profile][2]["definition"]
        self.assertEqual(created["tools"], [], "a cold proof is tool-less")

    def test_a_cold_proof_that_fails_before_the_profile_creates_nothing(self):
        unreadable = smoke.SmokeFailure("engine", "the Engine could not be read; the image is not assumed absent")
        cases = {
            "credentials present": ({"credentials": ("/state/worker/docker-config", ["config.json"])}, {}, "cold",
                                    "the Worker's credentials directory is not empty"),
            "Worker unreadable": ({"credentials": smoke.SmokeFailure("engine", "the running Worker is missing or ambiguous")}, {},
                                  "engine", "the running Worker is missing or ambiguous"),
            "image already there": ({"images": ("present",)}, {}, "cold", "the selected image is already on the Engine"),
            "Engine unreadable": ({"images": (unreadable,)}, {}, "engine", unreadable.detail),
            "no expected image": ({}, {"expect_image": None}, "cold", "a cold proof needs --expect-image and --await-worker-image"),
            "no Worker wait": ({}, {"await_worker_image": False}, "cold", "a cold proof needs --expect-image and --await-worker-image"),
        }
        for name, (engine_options, options, step, detail) in cases.items():
            with self.subTest(name):
                installation = FakeInstallation()
                engine = Engine(installation, **({"images": ("absent", "present")} | engine_options))
                passed, lines = run(installation, tool=None, engine=engine, cold_project="pandbox-proof",
                                    **({"expect_image": IMAGE, "await_worker_image": True} | options))
                self.assertFalse(passed)
                self.assertEqual((lines[-1]["result"], lines[-1]["step"], lines[-1]["detail"]), ("fail", step, detail))
                self.assertEqual(installation.calls, [], "the API was called")

    def test_docker_hub_names_the_exact_digest_the_worker_freezes(self):
        digest = "sha256:" + "b" * 64

        class Opener:
            def __init__(self, outcome):
                self.outcome, self.urls = outcome, []

            def open(self, request, timeout):
                self.urls.append((request.full_url, timeout))
                if isinstance(self.outcome, BaseException):
                    raise self.outcome
                return io.BytesIO(self.outcome)

        opener = Opener(json.dumps({"name": "7.4.5", "digest": digest}).encode())
        self.assertEqual(smoke.hub_image("redis", "7.4.5", opener=opener), "docker.io/library/redis@" + digest)
        self.assertEqual(opener.urls, [("https://hub.docker.com/v2/repositories/library/redis/tags/7.4.5", 20)])
        for name, outcome in {"no digest": b'{"name":"7.4.5"}', "short digest": b'{"digest":"sha256:abc"}', "not JSON": b"<html>",
                              "unreachable": OSError("down")}.items():
            with self.subTest(name), self.assertRaises(smoke.SmokeFailure) as failure:
                smoke.hub_image("redis", "7.4.5", opener=Opener(outcome))
            self.assertEqual(failure.exception.step, "hub")

    def test_the_command_line_passes_the_engine_and_cold_options(self):
        seen = {}
        with tempfile.TemporaryDirectory() as directory:
            jar = Path(directory, "cookies")
            jar.write_text("127.0.0.1\tFALSE\t/\tFALSE\t0\tpandbox_session\tfixture-session\n")
            originals = smoke.run, smoke.hub_image
            smoke.run = lambda api, **options: seen.update(options) or True
            smoke.hub_image = lambda service, version: f"docker.io/library/{service}@sha256:{version}"
            try:
                base = ["--base-url", "http://127.0.0.1:8080", "--cookie-jar", str(jar), "--version", "7.0.29"]
                self.assertEqual(smoke.main(base), 0)
                self.assertFalse(seen["await_worker_image"])
                self.assertFalse(seen["confirm_worker_image"])
                self.assertIsNone(seen["cold_project"])
                self.assertEqual(seen["engine"].command, ["docker"])
                self.assertEqual(smoke.main(base + ["--await-worker-image"]), 0)
                self.assertTrue(seen["await_worker_image"])
                self.assertEqual(smoke.main(base + ["--confirm-worker-image"]), 0)
                self.assertEqual((seen["await_worker_image"], seen["confirm_worker_image"]), (False, True))
                self.assertEqual(smoke.main(base + ["--await-worker-image", "--expect-hub-image", "--cold-worker-project", "pandbox-proof",
                                                    "--docker-context", "proof"]), 0)
                self.assertEqual((seen["expect_image"], seen["cold_project"], seen["engine"].command),
                                 ("docker.io/library/mongo@sha256:7.0.29", "pandbox-proof", ["docker", "--context", "proof"]))
                seen.clear()
                self.assertEqual(smoke.main(base + ["--expect-hub-image", "--expect-image", IMAGE]), 1)
                self.assertEqual(seen, {})
            finally:
                smoke.run, smoke.hub_image = originals

    def test_the_hosted_cold_pull_job_passes_the_cold_proof_options(self):
        workflow = Path(__file__).resolve().parents[1] / ".github/workflows/ci.yml"
        job = workflow.read_text().split("\n  service-cold-pull:\n", 1)[1]
        env = dict(re.findall(r"^          ([A-Z]+): '?([^'\n]+)'?$", job, re.MULTILINE))
        command = re.search(r"^ +sudo python3 -B (deploy/service_profile_smoke\.py .*?)$\n +(--version .*?)$", job, re.MULTILINE | re.DOTALL)
        argv = shlex.split((command[1].rstrip(" \\") + " " + command[2]).replace('"$base"', f"http://127.0.0.1:{env['PORT']}"))
        self.assertEqual(argv[0], "deploy/service_profile_smoke.py")
        argv = [env.get(arg[1:], arg) if arg.startswith("$") else arg for arg in argv[1:]]
        self.assertNotIn("--tool", argv, "the hosted cold pull is tool-less")
        seen = {}
        with tempfile.TemporaryDirectory() as directory:
            jar = Path(directory, "cookies")
            jar.write_text("127.0.0.1\tFALSE\t/\tFALSE\t0\tpandbox_session\tfixture-session\n")
            argv[argv.index("--cookie-jar") + 1] = str(jar)
            originals = smoke.run, smoke.hub_image
            smoke.run = lambda api, **options: seen.update(options, base_url=api.base_url) or True
            smoke.hub_image = lambda service, version: f"docker.io/library/{service}@{version}"
            try:
                self.assertEqual(smoke.main(argv), 0)
            finally:
                smoke.run, smoke.hub_image = originals
        self.assertEqual({key: seen[key] for key in ("service", "version", "tool", "expect_image", "await_worker_image", "cold_project", "base_url")},
                         {"service": "mongo", "version": env["MONGO"], "tool": None, "expect_image": f"docker.io/library/mongo@{env['MONGO']}",
                          "await_worker_image": True, "cold_project": env["PROJECT"], "base_url": f"http://127.0.0.1:{env['PORT']}"})
        self.assertEqual(seen["engine"].command, ["docker"], "the job's Engine is the ambient one")
        # The installation's Compose project is the one whose Worker is checked.
        self.assertIn('jq --arg project "$PROJECT"', job)
        self.assertIn(".project_name = $project", job)

    # The public job prints the Default capture by allowlist only: a marker in
    # any other field never reaches the log, while the observed cause does.
    def test_the_hosted_cold_pull_capture_prints_allowlisted_fields_only(self):
        workflow = Path(__file__).resolve().parents[1] / ".github/workflows/ci.yml"
        job = workflow.read_text().split("\n  service-cold-pull:\n", 1)[1]
        status_filter = re.search(r"tools status --output json 2>/dev/null \| jq -c '(.*?)' \|\|", job, re.DOTALL)[1]
        events_filter = re.search(r"docker logs \"\$worker\" 2>&1 \| jq -Rc '(.*?)' \| tail -n 60", job, re.DOTALL)[1]
        marker = "unlisted-field-marker-1980"
        status = {"status": "ready", "requested_revision": 1, "completed_revision": 0, "instance_id": marker,
                  "default_preparation": {"state": "retry_wait", "stage": "resolving_versions", "reason_code": "subprocess_failed",
                                          "reason": "see https://example.invalid/" + marker, "identity": marker, "source": "mise versions"},
                  "targets": [{"tool": "codex", "version": "0.174.0", "status": "queued", "build_key": marker,
                               "last_failure": {"code": "unit_source_unavailable", "message": marker}}]}
        events = "\n".join([
            json.dumps({"event": "catalog_attempt_result", "component_id": "github-cli", "error_code": "subprocess_failed",
                        "error": marker, "installation_id": marker, "attempt": 6, "nested": {"value": marker}}),
            json.dumps({"event": "audit", "component_id": marker}),
            "plain line " + marker,
        ])
        printed = ""
        for program, flags, data in ((status_filter, "-c", json.dumps(status)), (events_filter, "-Rc", events)):
            result = subprocess.run(["jq", flags, program], input=data, capture_output=True, text=True, check=True)
            printed += result.stdout
        self.assertNotIn(marker, printed)
        self.assertIn('"reason_code":"subprocess_failed"', printed)
        self.assertIn('"component_id":"github-cli"', printed)
        self.assertIn('"reason":"[url]"', printed)

    def test_waits_end_at_the_callers_deadline(self):
        clock = Clock()
        with self.assertRaises(smoke.SmokeFailure) as failure:
            smoke.wait("admission", 240, 2, lambda: {}, lambda value: False, clock=clock, sleep=clock.sleep, until=30)
        self.assertEqual(failure.exception.detail, "the caller's deadline ended the wait")
        self.assertEqual(clock.now, 30)
        clock = Clock()
        with self.assertRaises(smoke.SmokeFailure) as failure:
            smoke.wait("admission", 20, 2, lambda: {}, lambda value: False, clock=clock, sleep=clock.sleep, until=30)
        self.assertEqual(failure.exception.detail, "did not finish within 20 s")
        installation = FakeInstallation(admission=("waiting",))
        lines, clock = [], Clock()
        self.assertFalse(smoke.run(installation, version="7.0.29", log=lines.append, clock=clock, sleep=clock.sleep, deadline=10))
        self.assertEqual(json.loads(lines[-1][len(smoke.PREFIX):])["detail"], "the caller's deadline ended the wait")

    def test_a_scheduled_retry_is_one_observation_with_a_later_next_attempt(self):
        fact = {"state": "waiting", "reason_code": "service_image_unavailable", "reason": "The service image could not be downloaded.",
                "observed_at": "2026-12-07T10:00:00.5Z", "next_attempt_at": "2026-12-07T10:00:02Z"}
        self.assertTrue(smoke.scheduled_retry(fact))
        # Go trims trailing zeros, so the text order is not the time order.
        self.assertTrue(smoke.scheduled_retry(fact | {"observed_at": "2026-12-07T10:00:00Z", "next_attempt_at": "2026-12-07T10:00:00.25Z"}))
        self.assertFalse(smoke.scheduled_retry(fact | {"observed_at": "2026-12-07T10:00:00.5Z", "next_attempt_at": "2026-12-07T10:00:00Z"}))
        self.assertTrue(smoke.scheduled_retry(fact | {"next_attempt_at": "2026-12-07T02:00:01.123456789-08:00"}))
        for code in ("service_registry_unavailable", "service_registry_rate_limited"):
            self.assertTrue(smoke.scheduled_retry(fact | {"reason_code": code}))
        for change in ({"state": "blocked"}, {"state": "available"}, {"reason_code": ""}, {"reason": None},
                       {"reason_code": "service_image_inspection_failed"}, {"reason_code": "service_registry_wait"},
                       {"reason_code": "image_platform_mismatch"},
                       {"next_attempt_at": None}, {"observed_at": None}, {"next_attempt_at": "2026-12-07T10:00:00.5Z"},
                       {"next_attempt_at": "tomorrow"}):
            with self.subTest(change=change):
                self.assertFalse(smoke.scheduled_retry(fact | change))

    def test_the_cookie_jar_supplies_only_this_installations_session(self):
        with tempfile.TemporaryDirectory() as directory:
            jar = Path(directory, "cookies")
            jar.write_text("# Netscape HTTP Cookie File\n"
                           "#HttpOnly_127.0.0.1\tFALSE\t/\tFALSE\t0\tpandbox_session\tfixture-session\n"
                           "example.com\tFALSE\t/\tFALSE\t0\tother\tvalue\n")
            self.assertEqual(smoke.session_cookie(jar, "http://127.0.0.1:8080"), "pandbox_session=fixture-session")
            with self.assertRaises(smoke.SmokeFailure):
                smoke.session_cookie(jar, "http://localhost:8080")

    def test_the_http_client_sends_the_session_and_reads_execution_output(self):
        seen = []

        class Handler(http.server.BaseHTTPRequestHandler):
            def log_message(self, *args):
                pass

            def do_GET(self):
                seen.append((self.path, self.headers.get("Cookie"), self.headers.get("Origin")))
                if self.path.endswith("/stream"):
                    event = json.dumps({"encoding": "base64", "data": base64.b64encode(b'{"mongodb_version":"7.0.29"}\n').decode()})
                    body = f"event: output\ndata: {event}\n\n".encode()
                    self.send_response(200)
                elif self.path == "/missing":
                    body = b'{"error":"not found"}'
                    self.send_response(404)
                else:
                    body = b'{"profile":{"id":"default"}}'
                    self.send_response(200)
                self.send_header("Content-Length", str(len(body)))
                self.end_headers()
                self.wfile.write(body)

        server = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        threading.Thread(target=server.serve_forever, daemon=True).start()
        try:
            api = smoke.API(f"http://127.0.0.1:{server.server_port}", "pandbox_session=fixture-session")
            self.assertEqual(api("GET", "/v1/environment-profiles/default"), {"profile": {"id": "default"}})
            self.assertEqual(api.stream("/v1/executions/execution-1/stream"), '{"mongodb_version":"7.0.29"}\n')
            with self.assertRaises(smoke.SmokeFailure) as failure:
                api("GET", "/missing")
            self.assertIn("HTTP 404", failure.exception.detail)
        finally:
            server.shutdown()
            server.server_close()
        self.assertEqual(seen[0], ("/v1/environment-profiles/default", "pandbox_session=fixture-session", f"http://127.0.0.1:{server.server_port}"))

    def test_redirects_are_refused_so_the_cookie_stays_with_the_installation(self):
        elsewhere = []

        class Other(http.server.BaseHTTPRequestHandler):
            def log_message(self, *args):
                pass

            def do_GET(self):
                elsewhere.append((self.path, self.headers.get("Cookie")))
                self.send_response(200)
                self.send_header("Content-Length", "2")
                self.end_headers()
                self.wfile.write(b"{}")

            do_POST = do_GET

        other = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Other)

        class Redirecting(http.server.BaseHTTPRequestHandler):
            def log_message(self, *args):
                pass

            def do_GET(self):
                self.send_response(307)
                self.send_header("Location", f"http://localhost:{other.server_port}{self.path}")
                self.send_header("Content-Length", "0")
                self.end_headers()

            do_POST = do_GET

        installation = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Redirecting)
        for server in (other, installation):
            threading.Thread(target=server.serve_forever, daemon=True).start()
        try:
            api = smoke.API(f"http://127.0.0.1:{installation.server_port}", "pandbox_session=fixture-session")
            for method, body in (("GET", None), ("POST", {"name": "x"})):
                with self.assertRaises(smoke.SmokeFailure) as failure:
                    api(method, "/v1/environment-profiles", body)
                self.assertIn("HTTP 307", failure.exception.detail)
            self.assertEqual(api.stream("/v1/executions/execution-1/stream"), "")
        finally:
            for server in (installation, other):
                server.shutdown()
                server.server_close()
        self.assertEqual(elsewhere, [], "a request followed the redirect to another host")

    def test_each_run_names_its_profile_for_that_run_only(self):
        names = []
        for _ in range(2):
            installation = FakeInstallation()
            passed, lines = run(installation)
            self.assertTrue(passed, lines)
            names.append(next(call for call in installation.calls if call[:2] == ("POST", "/v1/environment-profiles"))[2]["name"])
        self.assertNotEqual(names[0], names[1])
        for name in names:
            self.assertRegex(name, r"^Service smoke mongo 7\.0\.29 [0-9a-f]{12}$")
            self.assertLessEqual(len(name), 80)



REDIS = "docker.io/library/redis@sha256:" + "3" * 64
WAITING = {"state": "waiting", "reason_code": "service_image_unavailable", "reason": "The service image could not be downloaded.",
           "observed_at": "2026-12-07T10:00:00.5Z", "next_attempt_at": "2026-12-07T10:00:02.5Z"}
NOT_STARTED = {"id": "redis", "state": "degraded",
               "start_failure": {"stage": "not_started", "reason_code": "service_image_unavailable", "message": "x"}}


class FakeOutage:
    """One installation through a registry outage: the Worker's fact, the sandbox, Retry and PING."""

    def __init__(self, *, facts=({"state": "pulling"}, WAITING), refused=NOT_STARTED, retried=("recovering", "ready"),
                 execution="succeeded", exit_code=0, answer="+PONG\n", workspace=("succeeded", 0, "outage-workspace-ok\n")):
        self.facts, self.refused, self.retried = list(facts), refused, list(retried)
        # Each managed command by its execution ID: final status, exit code, output.
        self.commands = {"execution-workspace": workspace, "execution-ping": (execution, exit_code, answer)}
        self.calls, self.retry_posted, self.deleted = [], False, False

    def profile(self):
        fact = advance(self.facts)
        return {"id": "profile-1", "revision": 1, "status": "ready", "admission": {"state": "admitted", "release_id": "release-1"},
                "ready": {"services": [{"id": "redis", "version": "7.4.5", "image": REDIS}]},
                "service_images": [{"id": "redis", "version": "7.4.5", "image": REDIS, **fact}]}

    def __call__(self, method, path, body=None, headers=None):
        self.calls.append((method, path, body, headers))
        if (method, path) in {("POST", "/v1/environment-profiles"), ("GET", "/v1/environment-profiles/profile-1")}:
            return {"profile": self.profile()}
        if (method, path) == ("POST", "/v1/sessions"):
            return {"session": {"id": "session-1", "status": "provisioning"}}
        if (method, path) == ("GET", "/v1/sessions/session-1"):
            if self.deleted:
                return {"session": {"id": "session-1", "status": "deleted"}}
            service = self.refused if not self.retry_posted else {"id": "redis", "state": advance(self.retried)}
            return {"session": {"id": "session-1", "status": "ready", "ready_for_work": True, "services": [service]}}
        if (method, path) == ("POST", "/v1/sessions/session-1/services/redis/retry"):
            self.retry_posted = True
            return {}
        if (method, path) == ("POST", "/v1/sessions/session-1/executions"):
            identity = "execution-workspace" if body["argv"] == smoke.OUTAGE_WORKSPACE_COMMAND else "execution-ping"
            return {"execution": {"id": identity, "status": "running"}}
        if method == "GET" and path.startswith("/v1/executions/"):
            identity = path.rsplit("/", 1)[1]
            status, exit_code, _ = self.commands[identity]
            return {"execution": {"id": identity, "status": status, "exit_code": exit_code}}
        if (method, path) == ("DELETE", "/v1/sessions/session-1?force=true"):
            self.deleted = True
            return {}
        if (method, path) == ("DELETE", "/v1/environment-profiles/profile-1"):
            return {}
        raise AssertionError(f"unexpected call {method} {path}")

    def stream(self, path):
        identity = path.removeprefix("/v1/executions/").removesuffix("/stream")
        return self.commands[identity][2]


class Registry:
    """A registry block as a context manager; records when it was entered and left."""

    def __init__(self, installation, enter_error=None, exit_error=None):
        self.installation, self.enter_error, self.exit_error, self.events = installation, enter_error, exit_error, []

    @contextmanager
    def blocked(self):
        if self.enter_error:
            raise self.enter_error
        self.events.append(("blocked", len(self.installation.calls)))
        try:
            yield
        finally:
            self.events.append(("restored", len(self.installation.calls)))
        if self.exit_error:
            raise self.exit_error


def outage(installation, engine, registry, **options):
    lines, clock = [], Clock()
    passed = smoke.run_outage(installation, engine=engine, blocked=registry.blocked, version="7.4.5", expect_image=REDIS,
                              log=lines.append, clock=clock, sleep=clock.sleep, **options)
    return passed, [json.loads(line[len(smoke.PREFIX):]) for line in lines]


def first(installation, method, path):
    return next(index for index, call in enumerate(installation.calls) if call[:2] == (method, path))


class RegistryOutageTest(unittest.TestCase):
    def test_the_outage_fails_the_target_then_retry_answers_in_the_same_sandbox(self):
        installation = FakeOutage()
        engine, registry = Engine(installation, images=("absent",)), Registry(installation)
        passed, lines = outage(installation, engine, registry)
        self.assertTrue(passed, lines)
        self.assertEqual([line.get("step", line.get("result")) for line in lines],
                         ["registry_blocked", "worker_failure", "sandbox", "workspace_command", "registry_restored", "ping", "pass"])
        self.assertEqual({key: lines[1][key] for key in ("image", "state", "reason_code", "observed_at", "next_attempt_at")},
                         {"image": REDIS, "state": "waiting", "reason_code": "service_image_unavailable",
                          "observed_at": WAITING["observed_at"], "next_attempt_at": WAITING["next_attempt_at"]})
        self.assertEqual({key: lines[2][key] for key in ("service_state", "reason_code", "workspace")},
                         {"service_state": "degraded", "reason_code": "service_image_unavailable", "workspace": "w" * 12})
        self.assertEqual({key: lines[3][key] for key in ("session", "exit_code", "output")},
                         {"session": "session-1", "exit_code": 0, "output": "outage-workspace-ok"})
        self.assertEqual(lines[5]["answer"], "+PONG")
        profile, session = first(installation, "POST", "/v1/environment-profiles"), first(installation, "POST", "/v1/sessions")
        retry = first(installation, "POST", "/v1/sessions/session-1/services/redis/retry")
        (_, blocked_at), (_, restored_at) = registry.events
        # The first command is the workspace command (asserted below).
        command = first(installation, "POST", "/v1/sessions/session-1/executions")
        self.assertEqual(installation.calls[command][3], {"Idempotency-Key": "service-outage-workspace-session-1"})
        self.assertLess(session, command)
        self.assertLess(command, restored_at, "the workspace command ran after the registry was restored")
        # The image was confirmed absent before the block; the profile and the
        # sandbox came while blocked; Retry only after the restore.
        self.assertEqual(engine.asked[0], ("image", REDIS, 0))
        self.assertEqual((blocked_at, profile), (0, 0))
        self.assertLess(session, restored_at)
        self.assertLessEqual(restored_at, retry)
        kind, image, asked_at = engine.asked[1]
        self.assertEqual((kind, image), ("image", REDIS))
        self.assertLessEqual(asked_at, session, "the Engine was read after the sandbox was requested")
        created = installation.calls[profile][2]
        self.assertEqual(created["definition"], {"tools": [], "services": [{"id": "redis", "selector": {"kind": "exact", "version": "7.4.5"}}]})
        commands = [call[2]["argv"] for call in installation.calls if call[:2] == ("POST", "/v1/sessions/session-1/executions")]
        self.assertEqual(commands, [smoke.OUTAGE_WORKSPACE_COMMAND, ["/bin/bash", "-ceu", smoke.REDIS_PING]])
        self.assertEqual(installation.calls[-1][:2], ("DELETE", "/v1/environment-profiles/profile-1"))

    def test_the_ping_script_prints_the_servers_one_reply_line(self):
        received = []

        class Redis(http.server.socketserver.StreamRequestHandler):
            def handle(self):
                received.append(self.rfile.readline())
                self.wfile.write(Redis.reply)

        server = http.server.socketserver.TCPServer(("127.0.0.1", 0), Redis)
        threading.Thread(target=server.serve_forever, daemon=True).start()
        self.assertEqual(smoke.REDIS_PING.count("/dev/tcp/redis/6379"), 1)
        script = smoke.REDIS_PING.replace("/dev/tcp/redis/6379", f"/dev/tcp/127.0.0.1/{server.server_address[1]}")
        try:
            for reply, printed in ((b"+PONG\r\n", "+PONG\n"), (b"-NOAUTH Authentication required.\r\n", "-NOAUTH Authentication required.\n")):
                Redis.reply = reply
                result = subprocess.run(["bash", "-ceu", script], capture_output=True, text=True, timeout=10, check=True)
                self.assertEqual(result.stdout, printed)
        finally:
            server.shutdown()
            server.server_close()
        self.assertEqual(received, [b"PING\r\n"] * 2)

    def test_each_outage_failure_names_its_step_and_restores_the_registry(self):
        unscheduled = WAITING | {"next_attempt_at": None}
        cases = {
            "worker never schedules": (dict(facts=({"state": "pulling"}, unscheduled)), {}, "worker_failure", "did not finish within 120 s"),
            "worker pulled it anyway": (dict(facts=({"state": "pulling"}, {"state": "available"})), {}, "worker_failure", "reached a failed state"),
            "worker blocked": (dict(facts=(WAITING | {"state": "blocked"},)), {}, "worker_failure", "reached a failed state"),
            "image reached the Engine": ({}, {"images": ("absent", "present")}, "outage", "the image reached the Engine while the registry was blocked"),
            "service started anyway": (dict(refused={"id": "redis", "state": "ready"}), {}, "sandbox",
                                       "the sandbox did not open with the service not started for its image"),
            "another reason": (dict(refused=NOT_STARTED | {"start_failure": NOT_STARTED["start_failure"] | {"reason_code": "service_exited"}}),
                               {}, "sandbox", "the sandbox did not open with the service not started for its image"),
            "two workspaces": ({}, {"workspaces": (["w" * 64, "v" * 64],)}, "sandbox", "the sandbox does not have exactly one workspace container"),
            "an inspection failure alone": (dict(facts=({"state": "pulling"}, WAITING | {"reason_code": "service_image_inspection_failed"})), {},
                                            "worker_failure", "did not finish within 120 s"),
            "a sibling's registry wait alone": (dict(facts=(WAITING | {"reason_code": "service_registry_wait"},)), {},
                                                "worker_failure", "did not finish within 120 s"),
            "workspace command fails": (dict(workspace=("failed", 1, "")), {}, "workspace_command",
                                        "the workspace did not run a command while the registry was blocked"),
            "workspace command prints something else": (dict(workspace=("succeeded", 0, "outage-workspace-ok\nmore\n")), {}, "workspace_command",
                                                        "the workspace did not run a command while the registry was blocked"),
            "workspace command never finishes": (dict(workspace=("running", None, "")), {}, "workspace_command", "did not finish within 45 s"),
        }
        for name, (installation_options, engine_options, step, detail) in cases.items():
            with self.subTest(name):
                installation = FakeOutage(**installation_options)
                engine = Engine(installation, **({"images": ("absent",)} | engine_options))
                registry = Registry(installation)
                passed, lines = outage(installation, engine, registry)
                self.assertFalse(passed)
                self.assertEqual((lines[-1]["result"], lines[-1]["step"], lines[-1]["detail"]), ("fail", step, detail))
                self.assertEqual([event for event, _ in registry.events], ["blocked", "restored"], "the registry stayed blocked")
                self.assertFalse(installation.retry_posted, "Retry ran during the outage")
                self.assertNotIn("registry_restored", [line.get("step") for line in lines])

    def test_only_the_targets_own_download_failure_passes_after_other_observations(self):
        inspection = WAITING | {"reason_code": "service_image_inspection_failed", "reason": "The Docker Engine could not be checked for this service image."}
        sibling = WAITING | {"reason_code": "service_registry_wait", "reason": "Another image is waiting for the registry."}
        for code in sorted(smoke.OWN_DOWNLOAD_FAILURES):
            with self.subTest(code=code):
                genuine = WAITING | {"reason_code": code, "observed_at": "2026-12-07T10:00:08Z", "next_attempt_at": "2026-12-07T10:00:13Z"}
                installation = FakeOutage(facts=({"state": "pulling"}, inspection, sibling, inspection, genuine))
                passed, lines = outage(installation, Engine(installation, images=("absent",)), Registry(installation))
                self.assertTrue(passed, lines)
                failure = next(line for line in lines if line.get("step") == "worker_failure")
                self.assertEqual((failure["reason_code"], failure["observed_at"]), (code, "2026-12-07T10:00:08Z"))

    def test_failures_after_the_restore_keep_the_sandbox_as_evidence(self):
        cases = {
            "Retry never starts it": (dict(retried=("recovering",)), {}, "retry", "did not finish within 180 s"),
            "no PONG": (dict(answer="-ERR\n"), {}, "ping", "the retried service did not answer PING from inside the sandbox"),
            "PONG without its status byte": (dict(answer="PONG\n"), {}, "ping", "the retried service did not answer PING from inside the sandbox"),
            "PING exits nonzero": (dict(execution="failed", exit_code=1, answer=""), {}, "ping",
                                   "the retried service did not answer PING from inside the sandbox"),
            "Retry replaced the workspace": ({}, {"workspaces": (["w" * 64], ["v" * 64])}, "ping", "Retry changed the sandbox's workspace container"),
        }
        for name, (installation_options, engine_options, step, detail) in cases.items():
            with self.subTest(name):
                installation = FakeOutage(**installation_options)
                engine = Engine(installation, **({"images": ("absent",)} | engine_options))
                passed, lines = outage(installation, engine, Registry(installation))
                self.assertFalse(passed)
                self.assertEqual((lines[-1]["step"], lines[-1]["detail"]), (step, detail))
                self.assertEqual((lines[-1]["profile"], lines[-1]["session"]), ("profile-1", "session-1"))
                self.assertFalse(any(call[0] == "DELETE" for call in installation.calls))

    def test_an_image_already_on_the_engine_or_an_unread_engine_stops_before_the_block(self):
        for name, images in {"present": ("present",), "unreadable": (smoke.SmokeFailure("engine", "unreadable"),)}.items():
            with self.subTest(name):
                installation = FakeOutage()
                registry = Registry(installation)
                passed, lines = outage(installation, Engine(installation, images=images), registry)
                self.assertFalse(passed)
                self.assertEqual(lines[-1]["step"], "outage" if name == "present" else "engine")
                self.assertEqual((registry.events, installation.calls), ([], []))

    def test_a_block_or_restore_that_fails_is_reported_as_the_registry_step(self):
        installation = FakeOutage()
        passed, lines = outage(installation, Engine(installation, images=("absent",)), Registry(installation, enter_error=ValueError("guard pulled")))
        self.assertFalse(passed)
        self.assertEqual((lines[-1]["step"], lines[-1]["detail"]), ("registry", "the registry could not be blocked: ValueError: guard pulled"))
        self.assertEqual(installation.calls, [])
        installation = FakeOutage()
        registry = Registry(installation, exit_error=ValueError("guard unreachable"))
        passed, lines = outage(installation, Engine(installation, images=("absent",)), registry)
        self.assertFalse(passed)
        self.assertEqual((lines[-1]["step"], lines[-1]["detail"]), ("registry", "the registry could not be restored: ValueError: guard unreachable"))
        self.assertEqual(lines[-1]["session"], "session-1")
        self.assertFalse(installation.retry_posted)
        installation = FakeOutage()

        def broken(*args, **kwargs):
            raise KeyError("a defect, not the registry")
        installation.stream = broken
        with self.assertRaises(KeyError):
            outage(installation, Engine(installation, images=("absent",)), Registry(installation))


if __name__ == "__main__":
    unittest.main()
