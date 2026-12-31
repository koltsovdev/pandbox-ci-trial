"""Prove clean native installs and ARM64 update and restore from the latest public release."""

from datetime import datetime
import http.cookiejar
import json
import os
import re
import time
from urllib.request import HTTPCookieProcessor, ProxyHandler, Request, build_opener

from release_build import bounded_file, write_new
from release_ci import NoRedirect, github_json
from release_crypto import approved_anchor
from release_host import AcceptanceError, CONTEXT, PORT, PROJECT, acceptance_phase, host_engine, registry_blocked, route_assets
from release_oci_layout import sha256
from release_tag import REPOSITORY
import public_release as release
import service_profile_smoke as service_smoke


# On a fresh ARM64 installation, background work started after 8 seconds
# and finished by second 41. Require a full quiet window between jobs.
BASELINE_IDLE_SECONDS = 45
BASELINE_POLL_SECONDS = 2
BASELINE_WAIT_SECONDS = 300
BASELINE_VERSION = "v0.1.5"
BASELINE_SOURCE = "9062cc5d38a115bc5b0098a3de8a218011421e9b"
BASELINE = {
    "install.py": "b32c24690aeaf7529510e2a0e001c386bf11d24647e161cadf2bcc01302bf127",
    "pandbox-v0.1.5-linux-arm64.tar.gz": "42d60d2c5e4e317fa0f148ea3c34187cd02934a6b58542a574994304e42bbd0b",
    "release-manifest.json": "11e6304d3d31f559f03a880b890f30bf71ef241aa2508ba862034bd43a975310",
    "release-manifest.signatures.json": "e3f409c50c8adce89cc8642633a995d8e8937f1b5e6ffc05c2c445fa458ac595",
}
ASSET_PATH = "/koltsovdev/pandbox/releases/download"
# The cold pull: a MongoDB other than the installation's own 7.0.30.
COLD_MONGO = "7.0.29"
# The registry outage: a Redis no other step pulls, and its guard.
OUTAGE_REDIS = "7.4.5"
GUARD_BUSYBOX = "1.37.0"


class Browser:
    def __init__(self, engine):
        self.engine = engine
        self.origin = f"http://127.0.0.1:{PORT}"
        self.cookies = http.cookiejar.CookieJar()
        self.client = build_opener(ProxyHandler({}), NoRedirect(), HTTPCookieProcessor(self.cookies))

    def api(self):
        """The owner's session for the public API, as service_profile_smoke reads it."""
        cookie = "; ".join(f"{item.name}={item.value}" for item in self.cookies)
        if not cookie:
            raise ValueError("release acceptance has no owner session for the API")
        return service_smoke.API(self.origin, cookie, opener=build_opener(ProxyHandler({}), service_smoke.RefuseRedirects))

    def request(self, path, payload=None):
        data = None if payload is None else json.dumps(payload).encode("utf-8")
        headers = {"Content-Type": "application/json", "Origin": self.origin}
        with self.client.open(Request(self.origin + path, data=data, headers=headers),
                              timeout=self.engine.remaining(10)) as response:
            return json.loads(response.read(1024 * 1024))

    def login(self, password, expected="authenticated"):
        state = self.request("/api/v1/auth/login", {"username": "fixture-owner", "password": password})
        if state.get("next_action") != expected:
            raise ValueError("release acceptance could not establish the owner session")

    def owner(self):
        owner = self.request("/api/v1/auth/me")["owner"]
        if owner.get("username") != "fixture-owner" or not owner.get("id"):
            raise ValueError("release acceptance owner identity differs")
        return owner["id"]

    def prove_no_live_login(self):
        integrations = self.request("/api/v1/integrations")["integrations"]
        for name in ("codex_connection", "claude_connection"):
            item = integrations[name]
            if item.get("state") != "not_connected" or item.get("can_launch") is not False or item.get("published"):
                raise ValueError("clean release acceptance has an unexpected provider connection")


def local_json(path):
    return json.loads(bounded_file(path, 4 * 1024 * 1024))


def asset_routes(version, assets, selected):
    names = (release.MANIFEST_NAME, release.SIGNATURES_NAME, selected.archive_name)
    return {f"{ASSET_PATH}/{version}/{name}": assets[name] for name in names}


def staged_candidate(signed, platform):
    assets = {name: signed.read(name) for name in signed.assets}
    selected = release.verify_manifest(assets[release.MANIFEST_NAME], assets[release.SIGNATURES_NAME],
                                       [approved_anchor()], signed.tag.version, platform)
    return assets, selected


def archived_baseline(work):
    # GitHub identifies the release. Only the reviewed pins authorize its bytes.
    latest = github_json(f"/repos/{REPOSITORY}/releases/latest", os.environ.get("GITHUB_TOKEN"))
    if not isinstance(latest, dict) or latest.get("tag_name") != BASELINE_VERSION:
        raise AcceptanceError("baseline_not_latest")
    destination = work / "baseline"
    destination.mkdir(mode=0o700)
    assets = {}
    for name, digest in BASELINE.items():
        path = destination / name
        release.download_release_file(BASELINE_VERSION, path, release.MAX_ARCHIVE_BYTES)
        assets[name] = bounded_file(path, release.MAX_ARCHIVE_BYTES)
        if sha256(assets[name]) != digest:
            raise ValueError(f"the archived {BASELINE_VERSION} acceptance asset changed")
    selected = release.verify_manifest(assets[release.MANIFEST_NAME], assets[release.SIGNATURES_NAME],
                                       [approved_anchor()], BASELINE_VERSION, "linux/arm64")
    if selected.source_sha != BASELINE_SOURCE:
        raise ValueError(f"the baseline manifest does not identify the published {BASELINE_VERSION}")
    release.verify_archive(selected, destination / selected.archive_name)
    return assets, selected


def running_image(engine, service):
    matches = engine.call([
        "ps", "--no-trunc", "--filter", f"label=com.docker.compose.project={PROJECT}",
        "--filter", f"label=com.docker.compose.service={service}", "--format", "{{.ID}}",
    ]).splitlines()
    if len(matches) != 1 or not re.fullmatch(r"[a-f0-9]{64}", matches[0]):
        raise ValueError("acceptance Compose service is missing or ambiguous")
    item = engine.inspect("container", matches[0])
    labels = item["Config"]["Labels"]
    if (item["Id"] != matches[0] or item["State"]["Running"] is not True
            or labels.get("com.docker.compose.project") != PROJECT
            or labels.get("com.docker.compose.service") != service):
        raise ValueError("release acceptance service identity changed")
    return item


def assert_release(engine, state, platform, selected, assets):
    receipt = local_json(state / "deployment.json")
    current = receipt["current"]
    expected = {"kind": "public", "version": selected.version, "source_sha": selected.source_sha, "platform": platform,
                "manifest_sha256": sha256(assets[release.MANIFEST_NAME]), "refs": selected.images}
    if any(current.get(name) != value for name, value in expected.items()):
        raise ValueError("installed release differs from the verified signed candidate")
    projection = local_json(state / "public/manager/identity.json")
    if (projection["installation_id"] != receipt["installation_id"]
            or any(projection.get(name) != current[name] for name in ("version", "manifest_sha256", "platform"))):
        raise ValueError("running Manager identity differs from the deployment receipt")
    for role, reference in selected.images.items():
        info = engine.inspect("image", reference)
        if (reference not in (info.get("RepoDigests") or []) or info["Id"] != current["images"][role]
                or info["Os"] + "/" + info["Architecture"] != platform):
            raise ValueError("release image did not resolve to its exact native manifest")
    for service, role in (("pandbox", "manager"), ("tool-worker", "tool_worker")):
        if running_image(engine, service)["Image"] != current["images"][role]:
            raise ValueError("running release service differs from its signed image")
    return receipt, current


def clean_install(engine, work, state, version, bootstrap, *, asset_route=None):
    with acceptance_phase("installer"):
        path = work / "install.py"
        write_new(path, bootstrap)
        result = engine.install(path, "--owner", "fixture-owner", "--project-name", PROJECT,
                                "--port", str(PORT), "--state-dir", str(state), "--version", version,
                                clean_state=state, asset_route=asset_route)
    with acceptance_phase("owner_handoff"):
        match = re.search(rb"^Temporary password: (\S+)$", result.stdout, re.MULTILINE)
        if match is None or (state / "public/install.py").read_bytes() != bootstrap:
            raise ValueError("installer did not retain the exact bootstrap and owner handoff")
    browser = Browser(engine)
    with acceptance_phase("owner_login"):
        browser.login(match[1].decode("utf-8"), "set_password")
    with acceptance_phase("owner_password_setup"):
        password = "release acceptance " + os.urandom(20).hex()
        configured = browser.request("/api/v1/auth/password", {"password": password, "confirmation": password})
        if configured.get("next_action") != "authenticated":
            raise ValueError("release acceptance did not complete owner setup")
    with acceptance_phase("integrations"):
        browser.prove_no_live_login()
    with acceptance_phase("owner_identity"):
        return browser, browser.owner(), password


def service_proofs(engine, browser, *, log=print):
    """On this run's own Engine: a cold service pull, then a registry outage.

    The cold pull opens a sandbox of a tool-less profile only after the
    Worker, without credentials, has downloaded the absent image. The outage
    blocks Docker Hub for the Engine, sees the Worker's own failure for the
    Redis digest and a sandbox open without Redis, then restores the registry
    and answers PING after Retry in the same sandbox.

    Each proof fails with its own acceptance code, service_cold_pull or
    service_outage, not the code of the enclosing host_engine phase.
    """
    api = browser.api()
    reader = service_smoke.DockerEngine(context=CONTEXT, env=engine.environment)
    report = lambda line: log(line, flush=True)
    with acceptance_phase("service_cold_pull"):
        mongo = service_smoke.hub_image("mongo", COLD_MONGO)
        if not service_smoke.run(api, service="mongo", version=COLD_MONGO, expect_image=mongo, await_worker_image=True,
                                 engine=reader, cold_project=PROJECT, deadline=engine.deadline, log=report):
            raise ValueError("the cold service pull did not pass")
    with acceptance_phase("service_outage"):
        redis = service_smoke.hub_image("redis", OUTAGE_REDIS)
        guard = service_smoke.hub_image("busybox", GUARD_BUSYBOX)
        if not service_smoke.run_outage(api, engine=reader, blocked=lambda: registry_blocked(engine, guard), version=OUTAGE_REDIS,
                                        expect_image=redis, deadline=engine.deadline, log=report):
            raise ValueError("the service registry outage did not pass")


def smoke(signed, platform, *, diagnostics=None):
    with acceptance_phase("signed_candidate"):
        assets, selected = staged_candidate(signed, platform)
    with acceptance_phase("host_engine"), host_engine(platform, diagnostics=diagnostics) as (engine, engine_id, work):
        state = work / "state"
        routes = asset_routes(signed.tag.version, assets, selected)
        with acceptance_phase("loopback_assets"), route_assets(engine, work, routes) as asset_route:
            # The candidate prepares its first Default from the tool
            # selections it ships, with no version lookup on the GitHub API.
            browser, _, _ = clean_install(engine, work, state, signed.tag.version, assets["install.py"],
                                          asset_route=asset_route)
        with acceptance_phase("deployment_identity"):
            assert_release(engine, state, platform, selected, assets)
        service_proofs(engine, browser)
        return {"schema": 1, "platform": platform, "engine_id": engine_id, "clean": True,
                "anonymous_ghcr": True, "service_cold_pull": True, "service_outage": True, "result": "pass"}


def mongo(engine):
    item = running_image(engine, "mongo")
    matches = [volume["Name"] for volume in item["Mounts"]
               if volume["Type"] == "volume" and volume["Destination"] == "/data/db" and volume["RW"]]
    if len(matches) != 1:
        raise ValueError("the native restore Mongo volume is missing or ambiguous")
    return item["Id"], matches[0]


def mongo_command(engine, container, expression):
    return engine.call(["exec", container, "mongosh", "--quiet", "--norc", "--eval", expression], timeout=15).strip()


def insert(engine, container, marker):
    expression = "print(db.getSiblingDB('updateproof').records.insertOne({_id:" + json.dumps(marker) + "}).acknowledged)"
    if mongo_command(engine, container, expression) != "true":
        raise ValueError("could not seed the native restore data fixture")


def markers(engine, container):
    query = "print(JSON.stringify(db.getSiblingDB('updateproof').records.find().sort({_id:1}).toArray()))"
    return [row["_id"] for row in json.loads(mongo_command(engine, container, query))]


def baseline_idle(status):
    # v0.1.5 counts delayed retries separately from the runnable queue.
    counts = [status[key] for key in ("active_count", "queued_count", "retry_count")]
    available = status["available_count"]
    if (any(type(n) is not int or n < 0 for n in counts)
            or available is not None and (type(available) is not int or available < 0)):
        raise ValueError("invalid baseline preparation counters")
    return status["worker_state"] == "ready" and available is not None and available > 0 and not any(counts)


def await_baseline_idle(browser):
    """Allow newer tools to finish after the first Default before the installer's room checks."""
    deadline = time.monotonic() + browser.engine.remaining(BASELINE_WAIT_SECONDS)
    idle_since = None
    print("Waiting for baseline preparation to settle", flush=True)
    while time.monotonic() < deadline:
        idle = baseline_idle(browser.request("/v1/preparation"))
        now = time.monotonic()
        if now >= deadline:
            break
        if not idle:
            idle_since = None
        elif idle_since is None:
            idle_since = now
        elif now - idle_since >= BASELINE_IDLE_SECONDS:
            print("Baseline preparation idle", flush=True)
            return
        time.sleep(min(BASELINE_POLL_SECONDS, deadline - now))
    raise AcceptanceError("baseline_preparation_timeout")


def update_restore(engine, work, state, signed, assets_a, selected_a, assets_b, selected_b):
    platform = "linux/arm64"
    browser, owner_id, password = clean_install(engine, work, state, BASELINE_VERSION, assets_a["install.py"])
    receipt_a, current_a = assert_release(engine, state, platform, selected_a, assets_a)
    container_a, volume_a = mongo(engine)
    with acceptance_phase("baseline_preparation"):
        await_baseline_idle(browser)
    insert(engine, container_a, "before-cutoff")
    saved = state / "public/install.py"
    routes = asset_routes(signed.tag.version, assets_b, selected_b)
    with acceptance_phase("loopback_assets"), route_assets(engine, work, routes) as asset_route:
        engine.install(saved, "update", "--version", signed.tag.version, "--state-dir", str(state),
                       worker=running_image(engine, "tool-worker")["Id"], asset_route=asset_route)
    receipt_b, current_b = assert_release(engine, state, platform, selected_b, assets_b)
    container_b, volume_b = mongo(engine)
    if (receipt_b["update"]["phase"] != "committed" or receipt_b["update"]["candidate_start_dispatched"] is not True
            or receipt_b["rollback"] != current_a or browser.owner() != owner_id or volume_b != volume_a
            or current_b["images"]["manager"] == current_a["images"]["manager"]
            or current_b["images"]["tool_worker"] == current_a["images"]["tool_worker"]
            or markers(engine, container_b) != ["before-cutoff"]):
        raise ValueError("the real update did not retain the exact baseline and its data")
    insert(engine, container_b, "after-cutoff")
    backups = list(state.glob("backups/*/receipt.json"))
    if len(backups) != 1:
        raise ValueError("the real update did not create one sealed backup")
    backup = backups[0]
    record = local_json(backup)
    cutoff = record["cutoff"]
    parsed = datetime.fromisoformat(cutoff.replace("Z", "+00:00"))
    if (record["installation_id"] != receipt_a["installation_id"] or record["operation_id"] != backup.parent.name
            or parsed.utcoffset() is None or parsed.utcoffset().total_seconds() != 0):
        raise ValueError("the sealed backup did not bind the installation and UTC cutoff")
    args = ("restore", "--backup", str(backup), "--state-dir", str(state))
    worker = running_image(engine, "tool-worker")["Id"]
    # Restore uses the installed, verified archive and local pinned images.
    refused = engine.install(saved, *args, success=False, worker=worker)
    lines = refused.stderr.splitlines()
    reason = f"Pandbox public operation refused: restore loses records written after {cutoff}. Confirm by repeating: "
    if (b"Pandbox public operation stage: restore_backup_verification" not in lines
            or not any(line.startswith(reason.encode("ascii")) for line in lines)):
        raise ValueError("restore did not refuse for the sealed data-loss cutoff")
    if markers(engine, container_b) != ["after-cutoff", "before-cutoff"]:
        raise ValueError("refused restore changed the running candidate data")
    engine.install(saved, *args, "--confirm-loss-after", cutoff, worker=worker)
    receipt, current = assert_release(engine, state, platform, selected_a, assets_a)
    restored, restored_volume = mongo(engine)
    browser.login(password)
    if (receipt["update"]["phase"] != "restored" or receipt["rollback"] is not None or browser.owner() != owner_id
            or receipt["installation_id"] != receipt_a["installation_id"] or current != current_a
            or markers(engine, restored) != ["before-cutoff"] or restored_volume == volume_a
            or engine.inspect("volume", volume_a)["Name"] != volume_a or (state / "worker/deploy-hold").exists()):
        raise ValueError("the real restore failed to recover the exact baseline and cutoff data")


def restore(signed, *, diagnostics=None):
    platform = "linux/arm64"
    with acceptance_phase("signed_candidate"):
        assets_b, selected_b = staged_candidate(signed, platform)
    with acceptance_phase("host_engine"), host_engine(platform, diagnostics=diagnostics) as (engine, engine_id, work):
        with acceptance_phase("archived_baseline"):
            assets_a, selected_a = archived_baseline(work)
        with acceptance_phase("update_restore"):
            update_restore(engine, work, work / "state", signed, assets_a, selected_a, assets_b, selected_b)
        return {"schema": 1, "platform": platform, "engine_id": engine_id, "result": "pass",
                "baseline_version": BASELINE_VERSION, "baseline_source": BASELINE_SOURCE,
                "baseline_restored": True, "prior_data_restored": True, "later_data_excluded": True}
