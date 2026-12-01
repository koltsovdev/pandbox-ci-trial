"""Run acceptance on a disk-backed, empty Unix Docker Engine in the hosted VM."""

from contextlib import contextmanager
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from ipaddress import ip_address, ip_network
import json
import os
from pathlib import Path
import socket
import ssl
import subprocess
import tempfile
from threading import Thread
import time

from release_build import PLATFORMS
import public_release as release


CONTEXT = "pandbox-release-acceptance"
PROJECT = "pandbox-release-proof"
PORT = 18080


def run(command, *, env=None, timeout=60, success=True):
    result = subprocess.run(command, stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, stderr=subprocess.PIPE,
                            env=env, timeout=timeout)
    if success and result.returncode:
        raise ValueError("hosted acceptance command failed")
    return result


class Engine:
    def __init__(self, environment, deadline):
        self.environment = environment
        self.deadline = deadline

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

    def install(self, bootstrap, *args, success=True):
        result = run(["python3", "-I", str(bootstrap), *args], env=self.environment,
                     timeout=self.remaining(), success=False)
        if (result.returncode == 0) != success:
            raise ValueError("public installer returned an unexpected status")
        return result


def root_environment(work):
    environment = {"PATH": "/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin", "HOME": "/root",
                   "LANG": "C.UTF-8", "DOCKER_CONFIG": str(work / "docker-config")}
    config = Path(environment["DOCKER_CONFIG"])
    config.mkdir(mode=0o700)
    (config / "config.json").write_bytes(b'{"auths":{}}')
    return environment


@contextmanager
def host_engine(target):
    if (os.geteuid() != 0 or os.environ.get("GITHUB_ACTIONS") != "true"
            or os.environ.get("RUNNER_ENVIRONMENT") != "github-hosted" or target not in PLATFORMS):
        raise ValueError("acceptance requires a disposable native GitHub-hosted VM")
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
                ["dockerd", "--config-file", str(daemon_config), "--host", endpoint, "--mtu", "1400",
                 "--data-root", str(work / "engine"), "--exec-root", str(work / "exec"),
                 "--pidfile", str(work / "dockerd.pid")],
                stdin=subprocess.DEVNULL, stdout=log, stderr=subprocess.STDOUT, env=environment,
            )
            try:
                end = time.monotonic() + 60
                engine = Engine(environment, end + 1100)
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
    if (config.get("Mirrors") or info.get("HTTPProxy") or info.get("HTTPSProxy")
            or config.get("IndexConfigs", {}).get("ghcr.io", {}).get("Secure") is False
            or os.path.lexists("/etc/docker/certs.d/ghcr.io") or not addresses
            or any(not addr.is_global or any(addr in cidr for cidr in insecure) for addr in addresses)
            or json.loads((Path(environment["DOCKER_CONFIG"]) / "config.json").read_bytes()) != {"auths": {}}):
        raise ValueError("hosted acceptance requires anonymous pulls from real GHCR")


@contextmanager
def asset_server(routes, certificate, key, *, port=443):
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

        def log_message(self, *_):
            return

    with ThreadingHTTPServer(("127.0.0.1", port), Handler) as server:
        tls = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
        tls.load_cert_chain(certificate, key)
        server.socket = tls.wrap_socket(server.socket, server_side=True)
        thread = Thread(target=server.serve_forever)
        thread.start()
        try:
            yield
        finally:
            server.shutdown()
            thread.join()


@contextmanager
def route_assets(engine, work, routes):
    cert, key = work / "fixture-ca.pem", work / "fixture-key.pem"
    run(["openssl", "req", "-x509", "-newkey", "rsa:2048", "-nodes", "-days", "1",
         "-subj", "/CN=github.com", "-addext", "subjectAltName=DNS:github.com",
         "-keyout", str(key), "-out", str(cert)], env=engine.environment)
    trust = work / "fixture-trust.pem"
    trust.write_bytes(Path("/etc/ssl/certs/ca-certificates.crt").read_bytes() + b"\n" + cert.read_bytes())
    hosts = Path("/etc/hosts")
    original = hosts.read_bytes()
    engine.environment["SSL_CERT_FILE"] = str(trust)
    try:
        hosts.write_bytes(b"127.0.0.1 github.com\n" + original)
        if {entry[4][0] for entry in socket.getaddrinfo("github.com", 443)} != {"127.0.0.1"}:
            raise ValueError("staged assets did not resolve to the loopback TLS server")
        with asset_server(routes, cert, key):
            yield
    finally:
        hosts.write_bytes(original)
        del engine.environment["SSL_CERT_FILE"]
