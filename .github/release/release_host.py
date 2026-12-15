"""Run acceptance on a disk-backed, empty Unix Docker Engine in the hosted VM."""

from collections import Counter
from contextlib import contextmanager
from http.client import HTTPException
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from ipaddress import ip_address, ip_network
import json
import os
from pathlib import Path
import re
import socket
import ssl
import subprocess
import tempfile
from threading import Thread
import time

from release_build import PLATFORMS
from release_oci_layout import PAYLOAD_PARSE_ERRORS
from release_receipts import ArtifactMetadataError
import public_release as release


CONTEXT = "pandbox-release-acceptance"
PROJECT = "pandbox-release-proof"
PORT = 18080
COMPOSE_ENGINE = "unix:///var/run/docker.sock"
QUOTA_IMAGE = "curlimages/curl:8.16.0@sha256:463eaf6072688fe96ac64fa623fe73e1dbe25d8ad6c34404a669ad3ce1f104b6"
GITHUB_CORE_RESERVE = 20
QUOTA_PROBE_SECONDS = 20
GITHUB_ASSET_HOSTS = ("github.com", "objects.githubusercontent.com", "release-assets.githubusercontent.com")
# Docker Hub's registry, token service and blob CDN, as the Engine reaches them.
DOCKER_HUB_REGISTRY = ("registry-1.docker.io", "auth.docker.io", "index.docker.io", "production.cloudflare.docker.com")
# Go programs, such as the Engine, reread /etc/hosts at most five seconds later.
HOSTS_SETTLE_SECONDS = 6
WORKER_LOOKUP = """
const dns = require('node:dns').promises;
Promise.all(process.argv.slice(1).map(async host =>
    [host, (await dns.lookup(host, {all: true})).map(result => result.address)]
)).then(results => console.log(JSON.stringify(Object.fromEntries(results)))).catch(() => process.exitCode = 1);
"""
# This launcher imports only the standard library before running the signed
# file. In particular, an archived updater must import its own verified code.
ASSET_LAUNCHER = r"""
from http.client import HTTPSConnection
import json
import runpy
import socket
import ssl
import sys
import urllib.request

bootstrap, certificate, port, encoded_routes, *args = sys.argv[1:]
routes = frozenset(json.loads(encoded_routes))
context = ssl.create_default_context(cafile=certificate)

class LoopbackTLS(HTTPSConnection):
    def connect(self):
        stream = socket.create_connection(("127.0.0.1", int(port)), timeout=self.timeout)
        try:
            self.sock = context.wrap_socket(stream, server_hostname="github.com")
        except BaseException:
            stream.close()
            raise

class FixtureAssets(urllib.request.AbstractHTTPHandler):
    handler_order = urllib.request.ProxyHandler.handler_order - 1

    def https_open(self, request):
        if request.get_method() != "GET" or request.full_url not in routes:
            return None
        response = self.do_open(LoopbackTLS, request)
        if response.status != 200:
            response.close()
            raise urllib.error.URLError("release fixture did not return the exact asset")
        return response

build_opener = urllib.request.build_opener
urllib.request.build_opener = lambda *handlers: build_opener(FixtureAssets(), *handlers)
sys.argv = [bootstrap, *args]
runpy.run_path(bootstrap, run_name="__main__")
"""
INSTALL_STAGES = frozenset((
    "source_identity", "ownership", "preflight", "state", "component_build", "prepare_builder", "quiesce",
    "dependencies", "local_artifact_verification", "owner_bootstrap", "runtime_capabilities",
    "application_readiness", "default_preparation", "complete",
))


class AcceptanceError(ValueError):
    def __init__(self, code):
        super().__init__(code)
        self.code = code


@contextmanager
def acceptance_phase(code):
    try:
        yield
    except (AcceptanceError, ArtifactMetadataError):
        raise
    except (OSError, HTTPException, ValueError, TypeError, KeyError, subprocess.SubprocessError, *PAYLOAD_PARSE_ERRORS):
        raise AcceptanceError(code) from None


def install_status(state):
    try:
        with (state / "install-status.json").open("rb") as stream:
            data = stream.read(4097)
        if 0 < len(data) <= 4096:
            status = release.decode_json(data, "installer status")
            if isinstance(status, dict):
                return status
    except (OSError, ValueError):
        pass
    return {}


def install_failure(status):
    # Never publish the state message or the installer's captured output.
    stage = status.get("stage")
    if status.get("status") == "failed" and isinstance(stage, str) and stage in INSTALL_STAGES:
        if stage == "dependencies" and status.get("reason_code") == "dependency_unavailable":
            return "installer_dependency_unavailable"
        return "installer_" + stage
    return "installer"


def run(command, *, env=None, timeout=60, success=True):
    result = subprocess.run(command, stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, stderr=subprocess.PIPE,
                            env=env, timeout=timeout)
    if success and result.returncode:
        raise ValueError("hosted acceptance command failed")
    return result


def verify_github_dns(engine=None, worker=None):
    with acceptance_phase("harness_github_resolver_unavailable"):
        if worker is None:
            resolutions = {
                host: [row[4][0] for row in socket.getaddrinfo(host, 443, type=socket.SOCK_STREAM)]
                for host in GITHUB_ASSET_HOSTS
            }
        else:
            # docker exec uses the Worker's mount and network namespaces.
            raw = engine.call(["exec", worker, "node", "-e", WORKER_LOOKUP, *GITHUB_ASSET_HOSTS], timeout=15)
            resolutions = json.loads(raw)
        if not isinstance(resolutions, dict) or set(resolutions) != set(GITHUB_ASSET_HOSTS):
            raise ValueError("missing GitHub resolver evidence")
        addresses = []
        for answers in resolutions.values():
            if not isinstance(answers, list) or not answers:
                raise ValueError("missing GitHub resolver answers")
            for answer in answers:
                if not isinstance(answer, str):
                    raise ValueError("invalid GitHub resolver answer")
                address = ip_address(answer)
                addresses.append(getattr(address, "ipv4_mapped", None) or address)
        if any(address.is_loopback for address in addresses):
            raise AcceptanceError("harness_github_alias_leak")
        if any(not address.is_global for address in addresses):
            raise ValueError("GitHub resolver did not return public addresses")
    print(f"harness_github_dns_ok resolver={'worker' if worker else 'host'}", flush=True)


def read_core_quota(engine, network):
    with acceptance_phase("github_api_quota_probe"):
        raw = engine.call([
            "run", "--rm", "--network", network, "--read-only", "--cap-drop=ALL",
            "--security-opt=no-new-privileges", QUOTA_IMAGE, "--disable", "--noproxy", "*", "--ipv4",
            "--silent", "--fail", "--max-time", "10", "--max-filesize", "65536",
            "https://api.github.com/rate_limit",
        ], timeout=QUOTA_PROBE_SECONDS)
        core = release.decode_json(raw.encode(), "GitHub rate limit")["resources"]["core"]
        remaining, limit, reset = (core[key] for key in ("remaining", "limit", "reset"))
        if (any(type(value) is not int for value in (remaining, limit, reset))
                or not 0 <= remaining <= limit or reset <= 0):
            raise ValueError("invalid anonymous GitHub core quota")
        return remaining, reset


def require_core_quota(engine, worker, reserve):
    network = "container:" + worker if worker else "bridge"
    egress = "worker_network_namespace" if worker else "isolated_docker_bridge"
    remaining, reset = read_core_quota(engine, network)
    if remaining >= GITHUB_CORE_RESERVE:
        return
    wait = max(0, reset - time.time()) + 1
    if wait + reserve + QUOTA_PROBE_SECONDS <= engine.deadline - time.monotonic():
        print(f"Waiting for anonymous GitHub core quota, remaining={remaining} reset={reset} egress={egress}",
              flush=True)
        time.sleep(wait)
        remaining, reset = read_core_quota(engine, network)
        if remaining >= GITHUB_CORE_RESERVE:
            return
    print(f"github_api_quota_exhausted remaining={remaining} reset={reset} egress={egress}", flush=True)
    raise AcceptanceError("github_api_quota_exhausted")


def diagnostic_fields(value):
    # Project only known structured fields. Messages, URLs, command output
    # and arbitrary nested values can carry secrets.
    if not isinstance(value, dict):
        return {}
    fields = {}
    code = r"[a-zA-Z][a-zA-Z0-9_-]{0,63}|[0-9]{1,9}"
    for key in ("level", "event", "outcome", "status", "state", "stage", "code", "reason_code", "error_code",
                "failure_class", "mise_stage", "mise_failure_kind", "mise_lock_issue", "component_id", "operation",
                "command_name", "collection", "mongo_error_name"):
        item = value.get(key)
        if isinstance(item, str) and re.fullmatch(code, item):
            fields[key] = item
    # Current logs pack up to 12 causes in a 4 KiB JSON string. Previous
    # releases use grouped or flattened fields. Keep the same artifact schema.
    packed = value.get("cause_chain")
    chain = None
    if isinstance(packed, str) and len(packed) <= 4096 and len(packed.encode("utf-8", "surrogatepass")) <= 4096:
        chain = diagnostic_json(packed)
    causes = chain.get("causes") if isinstance(chain, dict) else None
    for index in range(-1, 12):
        group = f"cause_{index}" if index >= 0 else ""
        nested = value.get(group)
        if isinstance(causes, list) and 0 <= index < len(causes) and isinstance(causes[index], dict):
            nested = causes[index]
        prefix = group + "_" if group else ""
        for key in ("error_type", "cause_code", "error_code", "reason_code", "failure_operation", "failure_reason"):
            item = nested.get(key, value.get(prefix + key)) if isinstance(nested, dict) else value.get(prefix + key)
            pattern = r"\*?[a-zA-Z_][a-zA-Z0-9_.]{0,95}" if key == "error_type" else code
            if isinstance(item, str) and re.fullmatch(pattern, item):
                fields[prefix + key] = item
    for key in ("attempt", "max_attempts", "duration_ms", "exit_code", "http_status", "queued_count", "failed_count",
                "requested_revision", "completed_revision", "infrastructure_retries", "active_count", "priority",
                "suppressed_count"):
        item = value.get(key)
        if type(item) is int and 0 <= item < 2**53:
            fields[key] = item
    for key, pattern in (("operation_id", r"[a-f0-9]{32}"), ("worker_id", r"[a-f0-9]{32}"),
                         ("artifact_key", r"[a-f0-9]{64}"),
                         ("time", r"[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}"
                                  r"(?:\.[0-9]{1,9})?(?:Z|[+-][0-9]{2}:[0-9]{2})")):
        item = value.get(key)
        if isinstance(item, str) and re.fullmatch(pattern, item):
            fields[key] = item
    for key in ("timed_out", "artifact_selected"):
        if type(value.get(key)) is bool:
            fields[key] = value[key]
    if value.get("tool") in ("codex", "claude", "gitlab-cli", "github-cli", "python", "workspace"):
        fields["tool"] = value["tool"]
    version = value.get("version")
    if isinstance(version, str) and re.fullmatch(r"[0-9]{1,6}(\.[0-9]{1,6}){2}", version):
        fields["version"] = version
    return fields


def diagnostic_json(data):
    try:
        return json.loads(data)
    except (ValueError, RecursionError):
        return None


def save_default_failure(environment, path, trigger):
    def docker(*args):
        try:
            reply = run(["docker", "--context", CONTEXT, *args], env=environment, timeout=4, success=False)
            if reply.returncode == 0:
                return reply.stdout, reply.stderr
        except (OSError, subprocess.SubprocessError):
            pass
        return None

    report = {"schema": 1, "stage": "default_preparation", "trigger": trigger,
              "tools_status": {"capture": "unavailable"}, "logs": {}}
    for service in ("pandbox", "tool-worker"):
        match = docker("ps", "--all", "--no-trunc", "--filter", f"label=com.docker.compose.project={PROJECT}",
                       "--filter", f"label=com.docker.compose.service={service}", "--format", "{{.ID}}")
        report["logs"][service] = {"capture": "unavailable"}
        if match is None or re.fullmatch(rb"[a-f0-9]{64}\n?", match[0]) is None:
            continue
        container = match[0].strip().decode("ascii")
        if service == "pandbox":
            status = docker("exec", container, "/app/pandbox", "tools", "status", "--output", "json")
            value = diagnostic_json(status[0]) if status is not None else None
            if isinstance(value, dict):
                report["tools_status"] = {
                    "capture": "ok", **diagnostic_fields(value),
                    **{key: diagnostic_fields(value.get(key)) for key in (
                        "default_preparation", "metadata", "builder", "materializer", "last_failure")},
                }
                targets = value.get("targets")
                if isinstance(targets, list):
                    report["tools_status"]["targets"] = [
                        diagnostic_fields(target) | {"last_failure": diagnostic_fields(target.get("last_failure"))}
                        for target in targets[:16] if isinstance(target, dict)
                    ]
        tail = docker("logs", "--tail", "100", container)
        if tail is not None:
            lines = (tail[0].splitlines() + tail[1].splitlines())[-100:]
            report["logs"][service] = {"capture": "ok", "lines": [
                diagnostic_fields(diagnostic_json(line)) or {"redacted": True} for line in lines
            ]}
    with path.open("x", encoding="utf-8") as output:
        json.dump(report, output, indent=2)
        output.write("\n")
    path.chmod(0o644)
    print("Default preparation diagnostics recorded", flush=True)


class Engine:
    def __init__(self, environment, deadline, diagnostics=None):
        self.environment = environment
        self.deadline = deadline
        self.diagnostics = diagnostics

    def call(self, args, timeout=60):
        return run(["docker", "--context", CONTEXT, *args], env=self.environment,
                   timeout=self.remaining(timeout)).stdout.decode("utf-8")

    def remaining(self, limit=1200):
        remaining = self.deadline - time.monotonic()
        if remaining <= 0:
            raise ValueError("hosted acceptance exceeded its work deadline")
        return min(limit, remaining)

    def inspect(self, kind, identity):
        item, = json.loads(self.call([kind, "inspect", identity]))
        return item

    def install(self, bootstrap, *args, quota_reserve, success=True, clean_state=None, worker=None, asset_route=None):
        """Run the installer after the GitHub DNS checks.

        quota_reserve is the time this call keeps for the rest of the
        acceptance while it waits for anonymous GitHub core quota, or None
        for a call that never waits for Default's version lookups. worker is
        the running Worker whose resolver is checked, and whose network the
        quota is read from.
        """
        verify_github_dns()
        if worker is not None:
            verify_github_dns(self, worker)
        if quota_reserve is not None:
            require_core_quota(self, worker, quota_reserve)
        bootstrap = bootstrap.absolute()
        launcher = ["-c", ASSET_LAUNCHER, str(bootstrap), *asset_route] if asset_route else [str(bootstrap)]
        try:
            result = run(["python3", "-I", *launcher, *args], env=self.environment,
                         timeout=self.remaining(), success=False)
        except subprocess.TimeoutExpired:
            if clean_state is not None and install_status(clean_state).get("stage") == "default_preparation":
                self.record_default_failure("bootstrap_timeout")
                raise AcceptanceError("installer_default_preparation") from None
            raise
        if (result.returncode == 0) != success:
            code = install_failure(install_status(clean_state)) if clean_state is not None else "installer"
            if code == "installer_default_preparation":
                clue = ("reconcile_deadline" if b"wait for default profile: context deadline exceeded" in result.stderr
                        else "bootstrap_exit")
                self.record_default_failure(clue)
            raise AcceptanceError(code)
        return result

    def record_default_failure(self, trigger):
        if self.diagnostics is None:
            return
        try:
            save_default_failure(self.environment, self.diagnostics, trigger)
        except OSError:
            print("Default preparation diagnostics could not be written", flush=True)


def root_environment(work):
    environment = {"PATH": "/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin", "HOME": "/root",
                   "LANG": "C.UTF-8", "DOCKER_CONFIG": str(work / "docker-config")}
    config = Path(environment["DOCKER_CONFIG"])
    config.mkdir(mode=0o700)
    (config / "config.json").write_bytes(b'{"auths":{}}')
    return environment


@contextmanager
def host_engine(target, *, diagnostics=None):
    if (os.geteuid() != 0 or os.environ.get("GITHUB_ACTIONS") != "true"
            or os.environ.get("RUNNER_ENVIRONMENT") != "github-hosted" or target not in PLATFORMS):
        raise ValueError("acceptance requires a disposable native GitHub-hosted VM")
    verify_github_dns()
    with tempfile.TemporaryDirectory(prefix="pandbox-release-", dir="/var/lib") as directory:
        work = Path(directory)
        release.protect_state_path(release.public_state_path(str(work / "state")))
        environment = root_environment(work)
        daemon_config = work / "daemon.json"
        daemon_config.write_text("{}")
        endpoint = "unix://" + str(work / "engine.sock")
        run(["systemctl", "stop", "docker.socket", "docker.service"], env=environment)
        run(["docker", "context", "create", CONTEXT, "--docker", f"host={endpoint}"], env=environment)
        environment["DOCKER_CONTEXT"] = CONTEXT
        with (work / "dockerd.log").open("xb") as log:
            process = subprocess.Popen(
                # The signed Compose graph mounts the standard socket even
                # when the installer CLI targets the private Docker context.
                ["dockerd", "--config-file", str(daemon_config), "--host", endpoint, "--host", COMPOSE_ENGINE,
                 "--mtu", "1400",
                 "--data-root", str(work / "engine"), "--exec-root", str(work / "exec"),
                 "--pidfile", str(work / "dockerd.pid")],
                stdin=subprocess.DEVNULL, stdout=log, stderr=subprocess.STDOUT, env=environment,
            )
            try:
                end = time.monotonic() + 60
                deadline = end + 1100
                if wall_deadline := os.environ.get("PANDBOX_ACCEPTANCE_DEADLINE"):
                    deadline = min(deadline, time.monotonic() + int(wall_deadline) - time.time())
                engine = Engine(environment, deadline, diagnostics)
                while time.monotonic() < end and process.poll() is None:
                    try:
                        info = json.loads(engine.call(["info", "--format", "{{json .}}"], timeout=4))
                    except (ValueError, subprocess.TimeoutExpired):
                        time.sleep(0.5)
                    else:
                        break
                else:
                    raise ValueError("empty local Unix Docker Engine did not become ready")
                verify_engine(engine, info, target)
                socket_environment = {name: value for name, value in environment.items() if name != "DOCKER_CONTEXT"}
                canonical_id = run(["docker", "--host", COMPOSE_ENGINE, "info", "--format", "{{.ID}}"],
                                   env=socket_environment, timeout=engine.remaining(4)).stdout.decode().strip()
                if not canonical_id or canonical_id != info["ID"]:
                    raise ValueError("the Compose socket does not resolve to the isolated Engine")
                yield engine, info["ID"], work
            finally:
                process.terminate()
                try:
                    process.wait(timeout=20)
                except subprocess.TimeoutExpired:
                    process.kill()
                    process.wait()


def verify_engine(engine, info, target):
    environment = engine.environment
    for target_type in ("image", "container", "volume"):
        if engine.call([target_type, "ls", "--quiet"] if target_type == "volume"
                       else [target_type, "ls", "--all", "--quiet"]).strip():
            raise ValueError("hosted acceptance Engine was not empty")
    arch = {"amd64": "amd64", "x86_64": "amd64", "arm64": "arm64", "aarch64": "arm64"}.get(info["Architecture"])
    if (info["OSType"] != "linux" or "linux/" + str(arch) != target or str(info["CgroupVersion"]) != "2"
            or int(info["ServerVersion"].split(".")[0]) < 28 or "name=rootless" in info["SecurityOptions"]):
        raise ValueError("hosted acceptance requires a native rootful Engine 28+ with cgroup v2")
    if engine.inspect("network", "bridge")["Options"].get("com.docker.network.driver.mtu") != "1400":
        raise ValueError("hosted acceptance Engine did not retain the working MTU")
    config = info["RegistryConfig"]
    insecure = [ip_network(cidr) for cidr in config.get("InsecureRegistryCIDRs", [])]
    addresses = {ip_address(row[4][0]) for row in socket.getaddrinfo("ghcr.io", 443, type=socket.SOCK_STREAM)}
    if (config.get("Mirrors") or any(info.get(key) for key in ("HTTPProxy", "HTTPSProxy", "HttpProxy", "HttpsProxy"))
            or config.get("IndexConfigs", {}).get("ghcr.io", {}).get("Secure") is False
            or os.path.lexists("/etc/docker/certs.d/ghcr.io") or not addresses
            or any(not addr.is_global or any(addr in cidr for cidr in insecure) for addr in addresses)
            or json.loads((Path(environment["DOCKER_CONFIG"]) / "config.json").read_bytes()) != {"auths": {}}):
        raise ValueError("hosted acceptance requires anonymous pulls from real GHCR")


@contextmanager
def asset_server(routes, certificate, key):
    hits = Counter()

    class Handler(BaseHTTPRequestHandler):
        def do_GET(self):
            data = routes.get(self.path)
            if data is None:
                self.send_error(404)
                return
            self.send_response(200)
            self.send_header("Content-Type", "application/octet-stream")
            self.send_header("Content-Length", str(len(data)))
            self.end_headers()
            self.wfile.write(data)
            hits[self.path] += 1

        def log_message(self, *_):
            return

    with ThreadingHTTPServer(("127.0.0.1", 0), Handler) as server:
        tls = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
        tls.load_cert_chain(certificate, key)
        server.socket = tls.wrap_socket(server.socket, server_side=True)
        thread = Thread(target=server.serve_forever)
        thread.start()
        try:
            yield server.server_port
        finally:
            server.shutdown()
            thread.join()
        if hits != dict.fromkeys(routes, 1):
            raise AcceptanceError("fixture_asset_hits")
        print(f"harness_candidate_asset_hits={sum(hits.values())}", flush=True)


@contextmanager
def route_assets(engine, work, routes):
    cert, key = work / "fixture-ca.pem", work / "fixture-key.pem"
    run(["openssl", "req", "-x509", "-newkey", "rsa:2048", "-nodes", "-days", "1",
         "-subj", "/CN=github.com", "-addext", "subjectAltName=DNS:github.com",
         "-keyout", str(key), "-out", str(cert)], env=engine.environment)
    with asset_server(routes, cert, key) as port:
        yield (str(cert), str(port), json.dumps(["https://github.com" + path for path in routes]))


@contextmanager
def registry_blocked(engine, guard, *, hosts=Path("/etc/hosts"), resolve=socket.getaddrinfo, pull=None, sleep=time.sleep):
    """Docker Hub's registry names resolve to loopback for this host's Engine until exit.

    The original /etc/hosts is restored in finally. guard is an image digest
    the Engine does not hold: its pull must fail while blocked, and succeed
    after the restore before the caller goes on. It only guards the block; the
    caller's evidence is its own target's failure.
    """
    if pull is None:
        def pull():
            return run(["docker", "--context", CONTEXT, "pull", "--quiet", guard], env=engine.environment,
                       timeout=engine.remaining(90), success=False).returncode == 0
    original = hosts.read_bytes()
    try:
        hosts.write_bytes(b"".join(b"127.0.0.1 " + name.encode("ascii") + b"\n" for name in DOCKER_HUB_REGISTRY) + original)
        for name in DOCKER_HUB_REGISTRY:
            if {entry[4][0] for entry in resolve(name, 443)} != {"127.0.0.1"}:
                raise ValueError("the Docker Hub registry block did not resolve to loopback")
        sleep(HOSTS_SETTLE_SECONDS)
        if pull():
            raise ValueError("the Engine pulled from Docker Hub while it was blocked")
        yield
    finally:
        hosts.write_bytes(original)
    for attempt in range(4):
        sleep(HOSTS_SETTLE_SECONDS)
        if pull():
            return
    raise ValueError("the Engine did not reach Docker Hub after the registry block was removed")
