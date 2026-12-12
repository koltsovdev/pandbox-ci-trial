#!/usr/bin/env python3
"""The user's path for a profile with a service, through the public API only.

Create a profile with one exact service version, wait until it is admitted,
open a sandbox of it, ask the service for its version from inside the sandbox,
then delete the sandbox and archive the profile. Every installation that can
reach its API runs the same steps: the GitLab Installation stand and the
hosted clean installs on GitHub. Engine checks stay with the caller, except
these reads of the Engine the docker command selects (--docker-context):

- --await-worker-image: after admission, wait until the Worker reports the
  frozen service image available, then confirm with docker image inspect that
  the Engine holds it. The digest is present before the first sandbox request.
- --confirm-worker-image: the same wait and read, after the service answered in
  the sandbox. The sandbox is still requested right after admission, as a user
  may; this only adds that the Worker reported the image the sandbox ran.
- --cold-worker-project: for an Engine that belongs to the run. Before the
  profile exists, the running Worker of that Compose project must mount an
  empty Docker credentials directory, and the selected image must be confirmed
  absent. A read that confirms neither presence nor absence fails the proof; it
  is never taken as absent.

run_outage is the registry outage on such an Engine; its caller blocks and
restores the registry and passes that as a context manager.

Output is one JSON object per line, prefixed with "service-profile-smoke:".
The last line has "result": "pass" or "fail"; a failure names its step and the
profile and sandbox it created, so the caller can add Engine diagnostics.

For disposable installations only. A failed run leaves the profile and the
sandbox it created as evidence, which a throwaway installation discards. A
lasting installation would need its diagnostics collected first, then those
recorded IDs cleaned up in a bounded finally step; this helper does not do
that. Each run names its profile uniquely, so a failed run does not block the
next one. The session cookie is sent only to the base URL: redirects are
refused, never followed.
"""

import argparse
import base64
import json
import re
import subprocess
import sys
import time
from datetime import datetime
import urllib.error
import urllib.request
import uuid
from pathlib import Path
from urllib.parse import urlsplit

PREFIX = "service-profile-smoke:"
QUERY_PROGRAMS = {"mongo": Path(__file__).with_name("service_profile_query.js")}
DOCKER_HUB_TAGS = "https://hub.docker.com/v2/repositories/library/{service}/tags/{version}"
WORKER_CREDENTIALS = "/run/pandbox-docker-config"
# A daemon that answered and does not hold the reference. A connection,
# permission or timeout failure never prints this.
NOT_FOUND = re.compile(r"\bNo such (image|object)\b", re.IGNORECASE)
# PING from the workspace to the sandbox's Redis, with bash only.
REDIS_PING = "exec 3<>/dev/tcp/redis/6379; printf 'PING\\r\\n' >&3; IFS= read -r -t 5 reply <&3; printf '%s\\n' \"${reply%$'\\r'}\""
TERMINAL_EXECUTION = {"succeeded", "failed", "canceled", "lost"}
# The Worker's scheduled failures of a digest's own download
# (internal/tools/service_image_outcomes.go). An inspection failure comes
# before any download, and a registry wait is set by another digest; neither
# proves that this image's download failed.
OWN_DOWNLOAD_FAILURES = {"service_image_unavailable", "service_registry_unavailable", "service_registry_rate_limited"}
# A command whose only output is one known line, run in the workspace while the
# registry is blocked.
OUTAGE_WORKSPACE_COMMAND = ["/bin/bash", "-ceu", "printf 'outage-workspace-%s\\n' ok"]
OUTAGE_WORKSPACE_OUTPUT = "outage-workspace-ok"


class SmokeFailure(Exception):
    def __init__(self, step, detail, **evidence):
        super().__init__(f"{step}: {detail}")
        self.step, self.detail, self.evidence = step, detail, evidence


class RefuseRedirects(urllib.request.HTTPRedirectHandler):
    """A redirect becomes an HTTP error, so the cookie never follows it."""

    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None


class API:
    """A JSON client that carries the browser session cookie and Origin."""

    def __init__(self, base_url, cookie, timeout=10, opener=None):
        self.base_url, self.cookie, self.timeout = base_url.rstrip("/"), cookie, timeout
        parts = urlsplit(self.base_url)
        self.origin = f"{parts.scheme}://{parts.netloc}"
        # A caller's opener must refuse redirects as RefuseRedirects does.
        self.opener = opener or urllib.request.build_opener(RefuseRedirects)

    def __call__(self, method, path, body=None, headers=None):
        data = None if body is None else json.dumps(body).encode()
        request = urllib.request.Request(self.base_url + path, data=data, method=method)
        request.add_header("Origin", self.origin)
        request.add_header("Content-Type", "application/json")
        request.add_header("Cookie", self.cookie)
        for name, value in (headers or {}).items():
            request.add_header(name, value)
        try:
            with self.opener.open(request, timeout=self.timeout) as response:
                payload = response.read()
        except urllib.error.HTTPError as error:
            with error:
                body = error.read(2048).decode("utf-8", "replace")
            raise SmokeFailure("api", f"{method} {path} returned HTTP {error.code}", body=body) from None
        except OSError as error:
            raise SmokeFailure("api", f"{method} {path} failed: {type(error).__name__}") from None
        return json.loads(payload) if payload else {}

    def stream(self, path, seconds=3):
        """Read an execution's output events until the stream closes or time runs out."""
        request = urllib.request.Request(self.base_url + path)
        request.add_header("Cookie", self.cookie)
        output = b""
        deadline = time.monotonic() + seconds
        try:
            with self.opener.open(request, timeout=seconds) as response:
                while time.monotonic() < deadline:
                    line = response.readline()
                    if not line:
                        break
                    if not line.startswith(b"data:"):
                        continue
                    try:
                        event = json.loads(line[5:])
                    except ValueError:
                        continue
                    if isinstance(event, dict) and event.get("encoding") == "base64" and "data" in event:
                        output += base64.b64decode(event["data"])
        except urllib.error.HTTPError as error:
            error.close()
        except OSError:
            pass
        return output.decode("utf-8", "replace")


def session_cookie(cookie_jar, base_url):
    """The cookies a curl cookie jar holds for this host, as a Cookie header."""
    host = urlsplit(base_url).hostname
    pairs = []
    for line in Path(cookie_jar).read_text().splitlines():
        if line.startswith("#HttpOnly_"):
            line = line[len("#HttpOnly_"):]
        elif line.startswith("#") or not line.strip():
            continue
        fields = line.split("\t")
        if len(fields) == 7 and fields[0].lstrip(".") == host:
            pairs.append(f"{fields[5]}={fields[6]}")
    if not pairs:
        raise SmokeFailure("login", "the cookie jar holds no session for this installation")
    return "; ".join(pairs)


def wait(step, budget, poll, read, done, failed=None, clock=time.monotonic, sleep=time.sleep, on_read=None, until=None):
    """Read until done; until is the caller's own deadline on the same clock, which ends the wait sooner."""
    deadline = clock() + budget
    capped = until is not None and until < deadline
    if capped:
        deadline = until
    while True:
        value = read()
        if on_read:
            on_read(value)
        if done(value):
            return value
        if failed and failed(value):
            raise SmokeFailure(step, "reached a failed state", state=value)
        if clock() >= deadline:
            raise SmokeFailure(step, "the caller's deadline ended the wait" if capped else f"did not finish within {budget} s", state=value)
        sleep(poll)


class DockerEngine:
    """The docker CLI against one Engine: the ambient one, or a context with its own environment."""

    def __init__(self, context=None, env=None, run=subprocess.run):
        self.command = ["docker", *(["--context", context] if context else [])]
        self.env, self.run = env, run

    def docker(self, *args, timeout=30):
        try:
            return self.run([*self.command, *args], capture_output=True, text=True, timeout=timeout, check=False, env=self.env)
        except (OSError, subprocess.TimeoutExpired) as error:
            raise SmokeFailure("engine", f"docker {' '.join(args[:2])} could not run: {type(error).__name__}") from None

    def image(self, image):
        """"present" or "absent"; a read that confirms neither fails the proof."""
        result = self.docker("image", "inspect", "--format", "{{.Id}}", image)
        if result.returncode == 0 and result.stdout.strip().startswith("sha256:"):
            return "present"
        if result.returncode != 0 and NOT_FOUND.search(result.stderr or ""):
            return "absent"
        raise SmokeFailure("engine", "the Engine could not be read; the image is not assumed absent", image=image,
                           stderr=(result.stderr or "")[-512:])

    def worker_credentials(self, project):
        """The Docker credentials directory the running Worker mounts, and its entries."""
        listed = self.docker("ps", "--no-trunc", "--filter", f"label=com.docker.compose.project={project}",
                             "--filter", "label=com.docker.compose.service=tool-worker", "--format", "{{.ID}}")
        ids = listed.stdout.split() if listed.returncode == 0 else []
        if len(ids) != 1:
            raise SmokeFailure("engine", "the running Worker is missing or ambiguous", project=project)
        inspected = self.docker("container", "inspect", "--format", "{{json .Mounts}}", ids[0])
        try:
            mounts = [item for item in json.loads(inspected.stdout) if item.get("Destination") == WORKER_CREDENTIALS]
        except (TypeError, ValueError):
            mounts = []
        if inspected.returncode or len(mounts) != 1 or mounts[0].get("Type") != "bind" or mounts[0].get("RW") is not False:
            raise SmokeFailure("engine", "the Worker does not mount one read-only credentials directory", project=project)
        source = Path(mounts[0]["Source"])
        try:
            return str(source), sorted(entry.name for entry in source.iterdir())
        except OSError as error:
            raise SmokeFailure("engine", f"the Worker's credentials directory could not be read: {type(error).__name__}",
                               directory=str(source)) from None

    def workspaces(self, session):
        """This sandbox's workspace containers, by their full IDs."""
        listed = self.docker("ps", "--all", "--no-trunc", "--filter", f"label=io.pandbox.session-id={session}",
                             "--filter", "label=io.pandbox.role=workspace", "--format", "{{.ID}}")
        if listed.returncode:
            raise SmokeFailure("engine", "the sandbox's workspace containers could not be listed", session=session)
        return sorted(listed.stdout.split())


def hub_image(service, version, opener=None, timeout=20):
    """The reference Docker Hub lists for this exact version now, as the Worker freezes it."""
    opener = opener or urllib.request.build_opener(RefuseRedirects)
    url = DOCKER_HUB_TAGS.format(service=service, version=version)
    try:
        with opener.open(urllib.request.Request(url, headers={"Accept": "application/json"}), timeout=timeout) as response:
            digest = json.loads(response.read(8 << 20)).get("digest")
    except (OSError, ValueError, AttributeError) as error:
        raise SmokeFailure("hub", f"Docker Hub did not list {service} {version}: {type(error).__name__}") from None
    if not isinstance(digest, str) or not re.fullmatch(r"sha256:[0-9a-f]{64}", digest):
        raise SmokeFailure("hub", f"Docker Hub listed no digest for {service} {version}")
    return f"docker.io/library/{service}@{digest}"


def instant(value):
    """An RFC 3339 time from the API (Go writes up to nine fractional digits), or None."""
    match = re.fullmatch(r"(\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d)(?:\.(\d{1,9}))?(Z|[+-]\d\d:\d\d)", value or "")
    if not match:
        return None
    whole, fraction, zone = match.groups()
    moment = datetime.fromisoformat(whole + ("+00:00" if zone == "Z" else zone))
    return moment.timestamp() + int((fraction or "0").ljust(9, "0")) / 1e9


def scheduled_retry(fact):
    """A failure of this digest's own download with its next attempt, from one observation."""
    observed, next_attempt = instant(fact.get("observed_at")), instant(fact.get("next_attempt_at"))
    return (fact.get("state") == "waiting" and fact.get("reason_code") in OWN_DOWNLOAD_FAILURES and bool(fact.get("reason"))
            and observed is not None and next_attempt is not None and next_attempt > observed)


def worker_image(profile, service, image):
    """The Worker's image fact for this service and frozen image, or {}."""
    for item in profile.get("service_images") or []:
        if item.get("id") == service and item.get("image") == image:
            return item
    return {}


def profile_summary(profile):
    return {key: profile.get(key) for key in ("id", "status", "admission", "preparation", "service_images")}


def emitter(log):
    def emit(**fields):
        log(PREFIX + json.dumps(fields, sort_keys=True, separators=(",", ":")))
    return emit


def service_choice(service, version):
    choice = {"id": service, "selector": {"kind": "exact", "version": version}}
    if service == "mongo":
        choice["mongo_mode"] = "standalone"
    return choice


def admitted_image(profile, service, version, expect_image):
    frozen = [item for item in (profile.get("ready") or {}).get("services", [])
              if item.get("id") == service and item.get("version") == version
              and (service != "mongo" or item.get("mongo_mode") == "standalone")]
    if len(frozen) != 1 or expect_image and frozen[0].get("image") != expect_image:
        raise SmokeFailure("admission", "the admitted release does not hold the selected service", ready=profile.get("ready"))
    return frozen[0]["image"]


def failure_line(emit, failure, started, clock, created):
    evidence = dict(failure.evidence)
    if isinstance(evidence.get("state"), dict) and "admission" in evidence["state"]:
        evidence["state"] = profile_summary(evidence["state"])
    emit(result="fail", step=failure.step, detail=failure.detail, seconds=round(clock() - started), **created, **evidence)


def run(api, *, service="mongo", version, tool=None, expect_image=None, await_worker_image=False, confirm_worker_image=False,
        log=print, run_id=None,
        clock=time.monotonic, sleep=time.sleep, engine=None, cold_project=None, deadline=None,
        admission_budget=240, image_budget=300, sandbox_budget=120, query_budget=45):
    started = clock()
    created = {}
    run_id = run_id or uuid.uuid4().hex[:12]
    emit = emitter(log)
    engine = engine or DockerEngine()

    try:
        if cold_project:
            # Before the profile exists: no credentials for the Worker's pull,
            # and the exact image confirmed absent on this Engine.
            if not (expect_image and await_worker_image):
                raise SmokeFailure("cold", "a cold proof needs --expect-image and --await-worker-image")
            directory, entries = engine.worker_credentials(cold_project)
            if entries:
                raise SmokeFailure("cold", "the Worker's credentials directory is not empty", directory=directory, entries=entries[:8])
            emit(step="worker_credentials", directory=directory, entries=0)
            if engine.image(expect_image) != "absent":
                raise SmokeFailure("cold", "the selected image is already on the Engine", image=expect_image)
            emit(step="cold", image=expect_image, engine="absent", seconds=round(clock() - started))
        tools = []
        if tool:
            default = api("GET", "/v1/environment-profiles/default")["profile"]
            versions = [item["version"] for item in (default.get("ready") or {}).get("tools", []) if item.get("id") == tool]
            if len(versions) != 1:
                raise SmokeFailure("tool", f"the Default profile has no ready {tool} to reuse")
            tools = [{"id": tool, "selector": {"kind": "exact", "version": versions[0]}}]
        definition = {"tools": tools, "services": [service_choice(service, version)]}
        name = f"Service smoke {service} {version} {run_id}"
        profile = api("POST", "/v1/environment-profiles", {"name": name, "definition": definition})["profile"]
        created["profile"] = profile["id"]
        seen = []

        def report_images(current):
            states = [{key: image.get(key) for key in ("id", "state", "reason_code") if image.get(key)}
                      for image in current.get("service_images") or []]
            if states and (not seen or seen[-1] != states):
                seen.append(states)
                emit(step="service_images", profile=current["id"], images=states, seconds=round(clock() - started))

        profile = wait("admission", admission_budget, 2,
                       lambda: api("GET", f"/v1/environment-profiles/{created['profile']}")["profile"],
                       lambda p: (p.get("admission") or {}).get("state") == "admitted",
                       lambda p: p.get("status") == "failed" or (p.get("admission") or {}).get("state") == "rejected",
                       clock, sleep, report_images, deadline)
        image = admitted_image(profile, service, version, expect_image)
        emit(step="admitted", profile=profile["id"], image=image, admitted_after_seconds=round(clock() - started))

        def worker_holds_image(before_sandbox):
            # "waiting" is a retry the Worker schedules itself; "blocked" needs an operator.
            reported = wait("worker_image", image_budget, 2,
                            lambda: api("GET", f"/v1/environment-profiles/{created['profile']}")["profile"],
                            lambda p: worker_image(p, service, image).get("state") == "available",
                            lambda p: worker_image(p, service, image).get("state") == "blocked",
                            clock, sleep, report_images, deadline)
            if engine.image(image) != "present":
                raise SmokeFailure("worker_image", "the Worker reported the image available, but the Engine does not hold it",
                                   image=image)
            emit(step="worker_image", image=image, state="available", engine="present", before_sandbox=before_sandbox,
                 seconds=round(clock() - started))
            return reported

        if await_worker_image:
            profile = worker_holds_image(True)

        session = api("POST", "/v1/sessions", {"profile_id": profile["id"], "profile_revision": profile["revision"],
                                               "release_id": profile["admission"]["release_id"], "capabilities": []},
                      {"Idempotency-Key": "service-profile-smoke-" + profile["id"]})["session"]
        created["session"] = session["id"]
        session = wait("sandbox", sandbox_budget, 1,
                       lambda: api("GET", f"/v1/sessions/{created['session']}")["session"],
                       lambda s: s.get("status") == "ready" and s.get("ready_for_work") is True,
                       lambda s: s.get("status") == "failed", clock, sleep, until=deadline)
        emit(step="sandbox", session=session["id"], ready_after_seconds=round(clock() - started))

        program = QUERY_PROGRAMS[service].read_text()
        execution = api("POST", f"/v1/sessions/{session['id']}/executions",
                        {"argv": ["/usr/local/bin/node", "-e", program, version], "working_dir": "/workspace/repo", "timeout_seconds": 30},
                        {"Idempotency-Key": "service-profile-smoke-query-" + session["id"]})["execution"]
        execution = wait("query", query_budget, 1, lambda: api("GET", f"/v1/executions/{execution['id']}")["execution"],
                         lambda e: e.get("status") in TERMINAL_EXECUTION, None, clock, sleep, until=deadline)
        output = api.stream(f"/v1/executions/{execution['id']}/stream") if hasattr(api, "stream") else ""
        answer = None
        for line in output.splitlines():
            try:
                answer = json.loads(line)
            except ValueError:
                continue
        if execution.get("status") != "succeeded" or execution.get("exit_code") != 0 or answer != {"mongodb_version": version}:
            raise SmokeFailure("query", "the service did not answer from inside the sandbox with the selected version",
                               execution={key: execution.get(key) for key in ("id", "status", "exit_code")}, output=output[:512])
        emit(step="query", answer=answer)
        if confirm_worker_image and not await_worker_image:
            worker_holds_image(False)

        api("DELETE", f"/v1/sessions/{session['id']}?force=true")
        wait("teardown", 60, 1, lambda: api("GET", f"/v1/sessions/{session['id']}")["session"],
             lambda s: s.get("status") == "deleted", None, clock, sleep, until=deadline)
        revision = api("GET", f"/v1/environment-profiles/{profile['id']}")["profile"]["revision"]
        api("DELETE", f"/v1/environment-profiles/{profile['id']}", {"expected_revision": revision})
    except SmokeFailure as failure:
        failure_line(emit, failure, started, clock, created)
        return False
    emit(result="pass", service=service, version=version, seconds=round(clock() - started), **created)
    return True


def run_command(api, session_id, argv, step, key, budget, clock, sleep, deadline):
    """Run one managed command in the sandbox's workspace; its final state and output."""
    execution = api("POST", f"/v1/sessions/{session_id}/executions",
                    {"argv": argv, "working_dir": "/workspace/repo", "timeout_seconds": 30},
                    {"Idempotency-Key": key})["execution"]
    execution = wait(step, budget, 1, lambda: api("GET", f"/v1/executions/{execution['id']}")["execution"],
                     lambda e: e.get("status") in TERMINAL_EXECUTION, None, clock, sleep, until=deadline)
    output = api.stream(f"/v1/executions/{execution['id']}/stream") if hasattr(api, "stream") else ""
    return execution, output


def session_service(session, service):
    return next((item for item in session.get("services") or [] if item.get("id") == service), {})


def run_outage(api, *, engine, blocked, version, expect_image, service="redis", log=print, run_id=None,
               clock=time.monotonic, sleep=time.sleep, deadline=None, admission_budget=240, image_budget=120,
               sandbox_budget=180, retry_budget=180, query_budget=45):
    """A registry outage on an Engine that belongs to the run.

    blocked() blocks the registry for the Engine and restores it on exit. While
    blocked, the Worker's own download of this exact image must fail and be
    rescheduled, a sandbox must open with the service not started because its
    image could not be downloaded, and its workspace must run a command. After the restore, Retry in the same
    sandbox must start the service, which answers PING from the workspace. Any
    error from blocking or restoring the registry fails the run as step
    "registry".
    """
    started = clock()
    created = {}
    run_id = run_id or uuid.uuid4().hex[:12]
    emit = emitter(log)
    phase = None
    try:
        if engine.image(expect_image) != "absent":
            raise SmokeFailure("outage", "the selected image is already on the Engine", image=expect_image)
        phase = "blocked"
        with blocked():
            phase = None
            emit(step="registry_blocked", seconds=round(clock() - started))
            definition = {"tools": [], "services": [service_choice(service, version)]}
            name = f"Service outage {service} {version} {run_id}"
            profile = api("POST", "/v1/environment-profiles", {"name": name, "definition": definition})["profile"]
            created["profile"] = profile["id"]
            read_profile = lambda: api("GET", f"/v1/environment-profiles/{created['profile']}")["profile"]
            profile = wait("admission", admission_budget, 2, read_profile,
                           lambda p: (p.get("admission") or {}).get("state") == "admitted",
                           lambda p: p.get("status") == "failed" or (p.get("admission") or {}).get("state") == "rejected",
                           clock, sleep, until=deadline)
            image = admitted_image(profile, service, version, expect_image)

            profile = wait("worker_failure", image_budget, 2, read_profile, lambda p: scheduled_retry(worker_image(p, service, image)),
                           lambda p: worker_image(p, service, image).get("state") in ("available", "blocked"), clock, sleep, until=deadline)
            fact = worker_image(profile, service, image)
            emit(step="worker_failure", image=image, state=fact["state"], reason_code=fact["reason_code"],
                 observed_at=fact["observed_at"], next_attempt_at=fact["next_attempt_at"])
            if engine.image(image) != "absent":
                raise SmokeFailure("outage", "the image reached the Engine while the registry was blocked", image=image)
            session = api("POST", "/v1/sessions", {"profile_id": profile["id"], "profile_revision": profile["revision"],
                                                   "release_id": profile["admission"]["release_id"], "capabilities": []},
                          {"Idempotency-Key": "service-outage-" + profile["id"]})["session"]
            created["session"] = session["id"]
            session = wait("sandbox", sandbox_budget, 1, lambda: api("GET", f"/v1/sessions/{created['session']}")["session"],
                           lambda s: s.get("status") == "ready" and s.get("ready_for_work") is True,
                           lambda s: s.get("status") == "failed", clock, sleep, until=deadline)
            refused = session_service(session, service)
            failure = refused.get("start_failure") or {}
            if (refused.get("state") != "degraded" or failure.get("stage") != "not_started"
                    or failure.get("reason_code") != "service_image_unavailable"):
                raise SmokeFailure("sandbox", "the sandbox did not open with the service not started for its image", service=refused)
            workspaces = engine.workspaces(session["id"])
            if len(workspaces) != 1:
                raise SmokeFailure("sandbox", "the sandbox does not have exactly one workspace container", workspaces=workspaces)
            emit(step="sandbox", session=session["id"], service_state=refused["state"], reason_code=failure["reason_code"],
                 workspace=workspaces[0][:12])
            # The workspace works during the outage, not only after it.
            execution, output = run_command(api, session["id"], OUTAGE_WORKSPACE_COMMAND, "workspace_command", "service-outage-workspace-" + session["id"],
                                            query_budget, clock, sleep, deadline)
            if execution.get("status") != "succeeded" or execution.get("exit_code") != 0 or output.splitlines() != [OUTAGE_WORKSPACE_OUTPUT]:
                raise SmokeFailure("workspace_command", "the workspace did not run a command while the registry was blocked",
                                   execution={key: execution.get(key) for key in ("id", "status", "exit_code")}, output=output[:512])
            emit(step="workspace_command", session=session["id"], exit_code=0, output=OUTAGE_WORKSPACE_OUTPUT)
            phase = "restored"
        phase = None
        emit(step="registry_restored", seconds=round(clock() - started))
        api("POST", f"/v1/sessions/{session['id']}/services/{service}/retry", {})
        session = wait("retry", retry_budget, 1, lambda: api("GET", f"/v1/sessions/{created['session']}")["session"],
                       lambda s: session_service(s, service).get("state") == "ready",
                       lambda s: s.get("status") in ("failed", "deleted"), clock, sleep, until=deadline)
        execution, output = run_command(api, session["id"], ["/bin/bash", "-ceu", REDIS_PING], "ping", "service-outage-ping-" + session["id"],
                                        query_budget, clock, sleep, deadline)
        if execution.get("status") != "succeeded" or execution.get("exit_code") != 0 or "+PONG" not in output.splitlines():
            raise SmokeFailure("ping", "the retried service did not answer PING from inside the sandbox",
                               execution={key: execution.get(key) for key in ("id", "status", "exit_code")}, output=output[:512])
        if engine.workspaces(session["id"]) != workspaces:
            raise SmokeFailure("ping", "Retry changed the sandbox's workspace container", before=workspaces)
        emit(step="ping", session=session["id"], answer="+PONG", workspace=workspaces[0][:12])
        api("DELETE", f"/v1/sessions/{session['id']}?force=true")
        wait("teardown", 60, 1, lambda: api("GET", f"/v1/sessions/{session['id']}")["session"],
             lambda s: s.get("status") == "deleted", None, clock, sleep, until=deadline)
        revision = api("GET", f"/v1/environment-profiles/{profile['id']}")["profile"]["revision"]
        api("DELETE", f"/v1/environment-profiles/{profile['id']}", {"expected_revision": revision})
    except SmokeFailure as failure:
        failure_line(emit, failure, started, clock, created)
        return False
    except Exception as error:
        if phase is None:
            raise
        failure_line(emit, SmokeFailure("registry", f"the registry could not be {phase}: {type(error).__name__}: {error}"),
                     started, clock, created)
        return False
    emit(result="pass", outage=service, version=version, seconds=round(clock() - started), **created)
    return True


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("--base-url", required=True)
    parser.add_argument("--cookie-jar", required=True, help="curl cookie jar of a signed-in owner")
    parser.add_argument("--service", default="mongo", choices=sorted(QUERY_PROGRAMS))
    parser.add_argument("--version", required=True, help="exact service version")
    parser.add_argument("--tool", help="also select this tool at the Default profile's ready version")
    parser.add_argument("--expect-image", help="the frozen image reference the release must hold")
    parser.add_argument("--expect-hub-image", action="store_true",
                        help="expect the digest Docker Hub lists for this exact version now")
    parser.add_argument("--await-worker-image", action="store_true",
                        help="before the first sandbox, wait until the Worker reports the frozen service image "
                             "available and the Docker Engine holds it")
    parser.add_argument("--confirm-worker-image", action="store_true",
                        help="after the service answered in the sandbox, wait until the Worker reports the frozen "
                             "service image available and the Docker Engine holds it")
    parser.add_argument("--cold-worker-project",
                        help="on an Engine that belongs to the run: before the profile, prove this Compose project's "
                             "Worker has no registry credentials and the selected image is absent")
    parser.add_argument("--docker-context", help="the docker context of the Engine to read (default: the ambient one)")
    args = parser.parse_args(argv)
    try:
        if args.expect_image and args.expect_hub_image:
            raise SmokeFailure("arguments", "use either --expect-image or --expect-hub-image")
        expect_image = hub_image(args.service, args.version) if args.expect_hub_image else args.expect_image
        api = API(args.base_url, session_cookie(args.cookie_jar, args.base_url))
    except SmokeFailure as failure:
        print(PREFIX + json.dumps({"result": "fail", "step": failure.step, "detail": failure.detail}))
        return 1
    passed = run(api, service=args.service, version=args.version, tool=args.tool, expect_image=expect_image,
                 await_worker_image=args.await_worker_image, confirm_worker_image=args.confirm_worker_image,
                 engine=DockerEngine(context=args.docker_context),
                 cold_project=args.cold_worker_project, log=lambda line: print(line, flush=True))
    return 0 if passed else 1


if __name__ == "__main__":
    sys.exit(main())
