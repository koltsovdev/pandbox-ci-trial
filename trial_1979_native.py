"""Trial-only transport and key for the exact 1979 composite."""

from contextlib import contextmanager
from dataclasses import dataclass, replace
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import os
import re
from pathlib import Path
import shutil
import socket
import ssl
import subprocess
import sys
from threading import Thread
import time
import tomllib
from urllib.parse import unquote, urlsplit
from unittest.mock import patch

HERE = Path(__file__).resolve().parent
PROOF = HERE / "candidate"
sys.path.insert(0, str(PROOF / ".github/release"))

import release_acceptance as acceptance
from release_build import PLATFORMS, REPOSITORIES, bounded_file, json_bytes
from release_bundle import SignedRelease, seal
from release_ci import exact_ci
from release_crypto import approved_anchor, derive_public_key
from release_host import AcceptanceError, CONTEXT, QUOTA_IMAGE, read_core_quota, run
import release_native
from release_oci_layout import Descriptor, IMAGE_TYPES, Layout, MAX_JSON_BYTES, copy_verified, read_image
from release_payload import sha256
from release_receipts import artifact_name, native_downloads
from release_registry import Registry
from release_upstream import PublicRegistry, platform_leaf
from release_tag import ReleaseTag, git, revision

TRIAL = "koltsovdev/pandbox-ci-trial"
TRIAL_ID = 1479775932
TRIAL_TAG = "v0.0.0-trial-1979-2"
COMPOSITE = "e3429112f654f5826fd867c1db6eecabd6c4cd2e"
TREE = "0537608bebc7c61aa463af3c22817b5fb368ecde"
FROZEN = "30a629704eba8dc168a9f3888031c355d0a0d685"
POLICY = "09940226db5b357b0ddc91bf7f3e61445633bc1c8e389a2b741d6186df2753cb"
WORK = Path(os.environ["RUNNER_TEMP"])
REGISTRY_CERT = Path("/etc/docker/certs.d/ghcr.io")


@dataclass(frozen=True)
class TrialTag(ReleaseTag):
    def verify_live(self, repo):
        expected = f"{self.tag_object}\trefs/tags/{TRIAL_TAG}\n".encode()
        remote = "https://github.com/" + TRIAL + ".git"
        if git(repo, "ls-remote", "--refs", remote, f"refs/tags/{TRIAL_TAG}") != expected:
            raise ValueError("native trial tag changed")
        if revision(PROOF, "HEAD") != COMPOSITE or revision(PROOF, "HEAD^{tree}") != TREE:
            raise ValueError("native trial checkout changed")


def admission():
    assert os.environ["GITHUB_REPOSITORY"] == TRIAL and os.environ["GITHUB_REPOSITORY_ID"] == str(TRIAL_ID)
    assert os.environ["GITHUB_EVENT_NAME"] == "push" and os.environ["GITHUB_REF"] == "refs/heads/diag/1979-ab-lock"
    assert revision(HERE, "HEAD") == os.environ["GITHUB_SHA"]
    ref = "refs/tags/" + TRIAL_TAG
    assert revision(HERE, ref) == "69af57e63de11854480c5ee7a37852e5cab6949a"
    assert revision(HERE, ref + "^{commit}") == "161f44679a5cc5e5e074f06032ccf051501f0d03"
    assert revision(PROOF, "HEAD^") == FROZEN
    tag = TrialTag(TRIAL, TRIAL_ID, 47247173159, 1, "v0.1.1", revision(HERE, ref), COMPOSITE, TREE,
                   sha256((PROOF / ".github/workflows/release.yml").read_bytes()))
    tag.verify_live(PROOF)
    return tag


def preflight():
    digest = sha256(os.environ.pop(release_native.SECRET).encode())
    print("Trial audit policy SHA-256", digest, flush=True)
    if digest != POLICY:
        sys.exit("Trial audit policy differs from the approved trial bytes.")


def build(tag, platform):
    frozen = replace(tag, repository="koltsovdev/pandbox", repository_id=1478543302, source=FROZEN)
    ci = exact_ci(frozen)
    print("Frozen parent CI", json.dumps(ci, sort_keys=True), flush=True)
    with patch("release_native.exact_ci", return_value=ci):
        release_native.build(PROOF, tag, platform, WORK / "native", os.environ["BUILDER"])


def audit(tag, platform):
    secret = os.environ.pop(release_native.SECRET)
    assert sha256(secret.encode()) == POLICY
    output = WORK / "audited"
    release_native.audit(PROOF, tag, platform, WORK / "native", output, secret)
    data = (output / "native-receipt.json").read_bytes()
    print(platform, "audit SHA-256", sha256(data), flush=True)
    with Path(os.environ["GITHUB_OUTPUT"]).open("a", encoding="ascii") as stream:
        stream.write("receipt_sha256=" + sha256(data) + "\n")


def routes_from(closed, platform):
    routes = {}
    for role, closure in closed.items():
        leaf = Descriptor.parse(closure["manifest"], IMAGE_TYPES, MAX_JSON_BYTES)
        image = read_image(STORE, leaf, platform)
        actual = image.closure()
        if actual != closure:
            raise ValueError("trial registry image differs from native audit")
        for kind, descriptors in (("manifests", [leaf]), ("blobs", [image.config, *image.layers])):
            for item in descriptors:
                ns = REPOSITORIES[role].removeprefix("ghcr.io/")
                routes[f"/v2/{ns}/{kind}/{item.digest}"] = (STORE, item)
    return routes


def proxy_routes(platform):
    namespace = "tecnativa/docker-socket-proxy"
    reference = "sha256:1f5038b54f06c3e18422902cf00ba21803d1c97805aae032e5e6673d532d3459"
    compose = (PROOF / "deploy/compose.yaml").read_text()
    assert f"ghcr.io/{namespace}:v0.5.0@{reference}" in compose
    token = Registry("", WORK).access_token(namespace, anonymous=True)
    upstream = PublicRegistry("https://ghcr.io", namespace, "Bearer " + token)
    root, document = upstream.pinned_manifest(reference)
    leaf = platform_leaf(root, document, platform)
    image = read_image(upstream, leaf, platform)
    store = Layout(WORK / "exact-public-proxy")
    (store.root / "blobs/sha256").mkdir(parents=True)
    routes = {}
    for kind, descriptors in (("manifests", tuple(dict.fromkeys((root, leaf)))),
                              ("blobs", (image.config, *image.layers))):
        for item in descriptors:
            with (store.root / item.object_key).open("xb") as output:
                copy_verified(upstream, item, output, manifest=kind == "manifests")
            routes[f"/v2/{namespace}/{kind}/{item.digest}"] = (store, item)
    print(f"Public Docker proxy closure pinned {platform} {leaf.digest}", flush=True)
    return routes


@contextmanager
def candidate_registry(engine, routes):
    class Handler(BaseHTTPRequestHandler):
        def reply(self, send_body):
            path = unquote(urlsplit(self.path).path)
            if path in ("/v2", "/v2/"):
                self.send_response(200)
                self.send_header("Docker-Distribution-Api-Version", "registry/2.0")
                self.send_header("Content-Length", "0")
                self.end_headers()
                return
            route = routes.get(path)
            if route is None:
                if re.fullmatch(r"/v2/(?:koltsovdev/pandbox/[a-z-]+|tecnativa/docker-socket-proxy)/"
                                r"(?:manifests|blobs)/[a-zA-Z0-9_.:-]{1,135}", path):
                    print("Trial transport missing exact path", path, flush=True)
                self.send_error(404)
                return
            store, item = route
            with store.open(item) as stream:
                self.send_response(200)
                self.send_header("Docker-Distribution-Api-Version", "registry/2.0")
                self.send_header("Content-Type", item.media_type if "/manifests/" in path else "application/octet-stream")
                self.send_header("Docker-Content-Digest", item.digest)
                self.send_header("Content-Length", str(item.size))
                self.end_headers()
                if send_body:
                    shutil.copyfileobj(stream, self.wfile, 1024 * 1024)

        def do_GET(self):
            self.reply(True)

        def do_HEAD(self):
            self.reply(False)

        def log_message(self, _format, request, status, *_):
            if self.path in ("/v2", "/v2/"):
                kind = "registry"
            else:
                kind = "manifest" if "/manifests/" in self.path else "blob"
            print(f"Candidate transport {self.command} {kind} HTTP {status}", flush=True)

    assert not REGISTRY_CERT.exists()
    cert, key = WORK / "registry-cert.pem", WORK / "registry-key.pem"
    run(["openssl", "req", "-x509", "-newkey", "rsa:2048", "-nodes", "-days", "1",
         "-subj", "/CN=ghcr.io", "-addext", "subjectAltName=DNS:ghcr.io",
         "-keyout", str(key), "-out", str(cert)], env=engine.environment)
    hosts = Path("/etc/hosts")
    original = hosts.read_bytes()
    with ThreadingHTTPServer(("127.0.0.2", 443), Handler) as server:
        tls = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
        tls.load_cert_chain(cert, key)
        server.socket = tls.wrap_socket(server.socket, server_side=True)
        thread = Thread(target=server.serve_forever)
        thread.start()
        try:
            REGISTRY_CERT.mkdir(parents=True)
            shutil.copyfile(cert, REGISTRY_CERT / "ca.crt")
            hosts.write_bytes(b"127.0.0.2 ghcr.io\n" + original)
            assert {entry[4][0] for entry in socket.getaddrinfo("ghcr.io", 443)} == {"127.0.0.2"}
            yield
        finally:
            hosts.write_bytes(original)
            shutil.rmtree(REGISTRY_CERT)
            server.shutdown()
            thread.join()


def read_and_report_quota(engine, network):
    remaining, reset = read_core_quota(engine, network)
    print(f"Anonymous core remaining={remaining} reset={reset} "
          f"egress={'bridge' if network == 'bridge' else 'worker'}", flush=True)
    return remaining, reset


def safe_worker_diagnostics(stderr):
    codes = set()
    for raw in stderr[-512 * 1024:].splitlines():
        if b"{" not in raw:
            continue
        try:
            value = json.loads(raw[raw.index(b"{"):])
        except (ValueError, RecursionError):
            continue
        if not isinstance(value, dict):
            continue
        event = value.get("event", "")
        if event in ("catalog_attempt_result", "catalog_failure_published"):
            component = value.get("component_id")
            code = value.get("error_code")
            if component in ("codex", "claude", "gitlab-cli", "github-cli") and isinstance(code, str):
                if re.fullmatch(r"[a-z_]{1,64}", code):
                    status = value.get("http_status")
                    status = status if type(status) is int and 100 <= status <= 599 else "-"
                    print(f"Catalog {component} error_code={code} http_status={status}", flush=True)
        if event in ("artifact_attempt_failed", "environment_profile_artifact_attempt_failed",
                     "environment_profile_preparation_failed",
                     "artifact_claim", "materializer_check_failed"):
            fields = (event, value.get("stage", ""), value.get("reason_code", value.get("error_code", "")),
                      value.get("mise_stage", ""), value.get("mise_failure_kind", ""), value.get("mise_lock_issue", ""))
            if all(isinstance(item, str) and re.fullmatch(r"[a-z_]{0,64}", item) for item in fields):
                codes.add(fields)
            backend = value.get("backend")
            if backend in TOOL_BACKENDS.values():
                print(f"Worker lock backend {backend}", flush=True)
            if value.get("timed_out") is True:
                print("Worker lock timed out", flush=True)
            code = value.get("exit_code")
            if type(code) is int and 0 <= code <= 255:
                print(f"Worker lock exit={code}", flush=True)
            error = value.get("error")
            if isinstance(error, str):
                clues = {
                    "no verified GitHub CLI archive was recorded for the target platform":
                        "github_cli_platform_archive_unverified",
                    "mise output exceeded its limit": "mise_output_limit",
                    "API rate limit exceeded": "github_api_rate_limit_exceeded",
                    "mise returned an invalid response during lock": "invalid_lock_response",
                    "mise lock command timed out": "lock_timed_out",
                    "mise lock command failed": "lock_command_failed",
                }
                for phrase, label in clues.items():
                    if phrase in error:
                        print("Mise lock evidence:", label, flush=True)
        failure = value.get("last_failure")
        if isinstance(failure, dict) and re.fullmatch(r"[a-z_]{1,64}", str(failure.get("code", ""))):
            codes.add(("worker_last_failure", "", failure["code"], "", "", ""))
    for event, stage, reason, mise_stage, mise_kind, lock_issue in sorted(codes):
        print(f"Worker event={event} stage={stage} reason_code={reason} mise_stage={mise_stage}"
              f" mise_kind={mise_kind} lock_issue={lock_issue}", flush=True)
    for clue in (b"default environment preparation failed", b"no space left on device", b"context deadline exceeded",
                 b"operation not permitted", b"cgroup", b"dial tcp", b"manifest unknown",
                 b"authorization required", b"buildx", b"duration exceeded"):
        if clue in stderr.lower():
            print("Installer stderr contains fixed clue:", clue.decode(), flush=True)


TOOL_BACKENDS = {
    "claude": "npm:@anthropic-ai/claude-code",
    "codex": "npm:@openai/codex",
    "github-cli": "aqua:cli/cli",
    "gitlab-cli": "gitlab:gitlab-org/cli",
}
VERSION_PATTERN = re.compile(r"[0-9]+\.[0-9]+\.[0-9]+(?:[-+][A-Za-z0-9.-]{1,32})?")
LOCK_SCRIPT = r"""
dir=$(mktemp -d /tmp/pandbox-mise-command-trial-XXXXXX)
cache=$(mktemp -d /opt/pandbox/mise-cache/pandbox-mise-cache-trial-XXXXXX)
trap 'rm -rf -- "$dir" "$cache"' EXIT
cd "$dir"
umask 077
printf '%s\n' "$1" >mise.toml
env -i PATH=/usr/local/bin:/usr/bin:/bin HOME="$dir" \
  XDG_CONFIG_HOME="$dir/config" MISE_CONFIG_DIR="$dir/config" MISE_DATA_DIR="$dir/data" \
  MISE_CACHE_DIR="$cache" MISE_STATE_DIR="$dir/state" MISE_USE_VERSIONS_HOST=0 \
  MISE_TRUSTED_CONFIG_PATHS="$dir" MISE_ALL_COMPILE=0 MISE_NODE_COMPILE=0 MISE_LOG_LEVEL=trace \
  /usr/local/bin/mise --no-hooks lock --platform "$2"
code=$?
if [ -f mise.lock ]; then
  printf '\nPANDBOX_TRIAL_LOCK\n'
  cat mise.lock
  printf '\nPANDBOX_TRIAL_DEPS\n'
  find .mise/locks -type f -exec sha256sum '{}' ';' 2>/dev/null || :
fi
exit "$code"
"""


def safe_lock_http(stderr):
    text = stderr.decode("utf-8", errors="replace")
    for line in text.splitlines():
        if "api.github.com" in line:
            status = re.search(r"(?:HTTP(?:/[0-9.]+)?\s+|status(?:\s+code)?[:= ]+)\s*([1-5][0-9]{2})", line, re.I)
            if status:
                print("Mise GitHub API HTTP status", status[1], flush=True)
    labels = {
        "secondary rate limit": "secondary_rate_limit",
        "api rate limit exceeded": "core_rate_limit",
        "abuse detection": "abuse_detection",
        "connection reset": "connection_reset",
        "timed out": "request_timeout",
        "checksum does not match": "checksum_mismatch",
        "no matching asset": "no_matching_asset",
        "libatomic.so.1": "libatomic_unavailable",
    }
    for clue, label in labels.items():
        if clue in text.lower():
            print("Mise replay diagnostic", label, flush=True)


def reproduce_lock(engine, worker, catalog):
    versions = {row["id"]: row["version"] for row in catalog
                if row.get("id") in TOOL_BACKENDS and VERSION_PATTERN.fullmatch(str(row.get("version")))}
    if set(versions) != set(TOOL_BACKENDS):
        print("Exact four-tool lock replay unavailable", flush=True)
        return
    cmd = ["docker", "--context", CONTEXT, "exec", worker, "/bin/sh", "-c", LOCK_SCRIPT,
           "trial-lock", "[tools]\n" + "".join(
               f'"{TOOL_BACKENDS[tool]}" = "{version}"\n' for tool, version in sorted(versions.items())
           ), "linux-arm64"]
    result = run(cmd, env=engine.environment, timeout=engine.remaining(145), success=False)
    print("Exact four-tool lock replay exit", result.returncode, flush=True)
    safe_lock_http(result.stderr)
    raw, _, deps = result.stdout.partition(b"\nPANDBOX_TRIAL_LOCK\n")[2].partition(b"\nPANDBOX_TRIAL_DEPS\n")
    if not raw:
        print("Exact four-tool lock replay produced no lock file", flush=True)
        print("Lock validation result", "command_failed" if result.returncode else "rejected:missing_mise_lock", flush=True)
    elif len(raw) <= 4 * 1024 * 1024:
        lock = tomllib.loads(raw.decode("utf-8"))
        records = lock.get("tools", {}).get("aqua:cli/cli", [])
        for row in records:
            version = row.get("version")
            backend = row.get("backend")
            if isinstance(version, str) and VERSION_PATTERN.fullmatch(version):
                print("GitHub CLI lock row", version, "backend",
                      backend if backend == "aqua:cli/cli" else ("absent" if backend is None else "other"),
                      "platform_table", "platforms.linux-arm64" in row,
                      "provenance_only", set(row) <= {"version", "backend", "specifiers", "provenance"}, flush=True)
        gh = next((row for row in records
                   if row.get("version") == versions["github-cli"] and row.get("backend") == "aqua:cli/cli"), None)
        problem = ""
        if gh is None:
            problem = "exact_version_backend_entry"
            print("GitHub CLI exact version/backend entry absent", flush=True)
        else:
            fields = gh.get("platforms.linux-arm64")
            print('[[tools."aqua:cli/cli"]] version=' + gh["version"] + " backend=aqua:cli/cli", flush=True)
            print('[tools."aqua:cli/cli"."platforms.linux-arm64"]', "present" if fields else "absent", flush=True)
            if not fields:
                problem = "platforms.linux-arm64"
            if fields:
                candidate = urlsplit(fields.get("url", ""))
                url = candidate.geturl() if (candidate.netloc == "github.com" and candidate.scheme == "https"
                    and not candidate.query and not candidate.fragment and re.fullmatch(
                        r"/cli/cli/releases/download/[A-Za-z0-9_.-]+/gh_[A-Za-z0-9_.-]+\.tar\.gz", candidate.path
                    )) else "missing_or_other"
                checksum = fields.get("checksum", "")
                if not re.fullmatch(r"sha256:[a-f0-9]{64}", checksum):
                    checksum = "missing_or_invalid"
                print("GitHub CLI platform entry url", url, "checksum", checksum, flush=True)
                if url == "missing_or_other":
                    problem = "platform_url"
                elif checksum == "missing_or_invalid":
                    problem = "platform_checksum"
        if not problem:
            dep_hashes = {}
            for desc in deps.splitlines():
                digest, _, path = desc.decode("ascii").partition("  ")
                if re.fullmatch(r"\.mise/locks/[A-Za-z0-9_.@/+:-]+", path):
                    dep_hashes[path] = digest
            refs = re.findall(rb'aube = \{ path = "([^"]+)", digest = "sha256:([a-f0-9]{64})" \}', raw)
            if b"aube =" in raw and not refs:
                problem = "malformed_aube_reference"
            for ref, digest in refs:
                base = ref.decode("ascii")
                if not dep_hashes.get(base + "/package.json"):
                    problem = "aube_package_json_missing"
                    break
                if not dep_hashes.get(base + "/aube-lock.yaml"):
                    problem = "aube_lock_yaml_missing"
                    break
                if dep_hashes[base + "/aube-lock.yaml"] != digest.decode("ascii"):
                    problem = "aube_lock_digest"
                    break
            if not problem and len(dep_hashes) != 2 * len(refs):
                problem = "unexpected_aube_lock_file"
        print("Lock validation result",
              "command_failed" if result.returncode else ("rejected:" + problem if problem else "accepted"), flush=True)
    version = versions["github-cli"]
    request = [
        "run", "--rm", "--network", "container:" + worker, "--read-only", "--cap-drop=ALL",
        "--security-opt=no-new-privileges", QUOTA_IMAGE, "--disable", "--noproxy", "*", "--ipv4",
        "--silent", "--max-time", "10", "--max-filesize", "262144",
        "--write-out", "\nPANDBOX_HTTP\n%{http_code}\n%header{x-ratelimit-remaining}\n"
                       "%header{x-ratelimit-reset}\n%header{retry-after}\n",
    ]
    for probe, url in (
        ("exact_release", f"https://api.github.com/repos/cli/cli/releases/tags/v{version}"),
        ("recent_releases", "https://api.github.com/repos/cli/cli/releases?per_page=5"),
    ):
        response = engine.call([*request, url], timeout=20)
        body, delimiter, trailer = response.rpartition("\nPANDBOX_HTTP\n")
        assert delimiter
        http, remaining, reset, retry_after, *_ = trailer.split("\n")
        print("Worker GitHub", probe, "HTTP", int(http),
              "remaining", remaining if remaining.isdigit() else "-",
              "reset", reset if reset.isdigit() else "-",
              "retry_after", retry_after if retry_after.isdigit() else "-",
              "secondary_limit", "secondary rate limit" in body.lower(),
              "abuse_detection", "abuse detection" in body.lower(), flush=True)


def default_preparation(engine):
    query = """
const d = db.getSiblingDB("pandbox");
const profile = d.environment_profiles.findOne({_id:"default"}, {status:1,desired:1,ready:1,work:1,failure:1});
const ids = ["codex","claude","gitlab-cli","github-cli"];
const slot = profile?.desired || profile?.ready || {};
print(JSON.stringify({
  status:profile?.status,
  work:{stage:profile?.work?.stage, code:profile?.work?.reason_code},
  unresolved:ids.find(id=>profile?.failure==="Versions could not be resolved for "+id),
  frozen:(slot.tools||[]).map(({id,version})=>({id,version})),
  latest:d.tool_catalogs.find({"key.component_id":{$in:ids}},{key:1,latest:1,refresh:1}).limit(12).toArray()
    .map(c=>({id:c.key.component_id,version:c.latest?.release?.version,phase:c.refresh?.phase,
       code:c.refresh?.failure?.code,stage:c.refresh?.failure?.stage,http:c.refresh?.failure?.http_status})),
  artifacts:d.tool_artifacts.find({$or:[{tool:{$in:ids}}, {_id:slot.workspace_build_key}]},
    {tool:1,version:1,stage:1,status:1,"last_failure.stage":1,"last_failure.code":1})
    .sort({updated_at:-1}).limit(12).toArray()
}));
"""
    try:
        container, _ = acceptance.mongo(engine)
        data = json.loads(acceptance.mongo_command(engine, container, query))
    except Exception as error:
        print(f"Default preparation readback unavailable: {type(error).__name__}", flush=True)
        return
    identifier = r"[a-z][a-z0-9_-]{0,63}"
    version = r"[0-9]+\.[0-9]+\.[0-9]+(?:[-+][a-zA-Z0-9.-]{1,32})?"

    def safe(item, pattern, default="-"):
        return item if isinstance(item, str) and re.fullmatch(pattern, item) else default

    print(f"Default profile status {safe(data.get('status'), identifier)}", flush=True)
    print("Default work", safe(data["work"].get("stage"), identifier), safe(data["work"].get("code"), identifier),
          "unresolved component", safe(data.get("unresolved"), identifier), flush=True)
    for item in data["frozen"]:
        print("Default frozen", safe(item.get("id"), identifier), safe(item.get("version"), version), flush=True)
    for item in data["latest"]:
        http = item.get("http")
        http = http if type(http) is int and 100 <= http <= 599 else "-"
        print("Default latest", safe(item.get("id"), identifier), safe(item.get("version"), version),
              "phase", safe(item.get("phase"), identifier), "failure", safe(item.get("stage"), identifier),
              safe(item.get("code"), identifier), "http", http, flush=True)
    for item in data["artifacts"]:
        failure = item.get("last_failure") or {}
        print("Artifact", safe(item.get("tool"), identifier, "workspace"), safe(item.get("version"), version),
              "status", safe(item.get("status"), identifier), "stage", safe(item.get("stage"), identifier),
              "failure", safe(failure.get("stage"), identifier), safe(failure.get("code"), identifier), flush=True)
    try:
        worker = acceptance.running_image(engine, "tool-worker")["Id"]
        read_and_report_quota(engine, "container:" + worker)
        command = ["docker", "--context", CONTEXT, "logs", "--tail", "150", worker]
        logs = run(command, env=engine.environment, timeout=10, success=False)
        safe_worker_diagnostics(logs.stdout + logs.stderr)
        reproduce_lock(engine, worker, data["latest"])
    except Exception as error:
        print(f"Worker diagnostics unavailable: {type(error).__name__}", flush=True)


def signed_fixture(tag, platform):
    global STORE
    tar_root = WORK / "downloads"
    native_root = WORK / "native-receipts"
    artifacts = {}
    for platform in PLATFORMS:
        arch = platform.split("/")[1].upper()
        artifacts[platform] = {
            "id": int(os.environ["NATIVE_ID_" + arch]),
            "digest": "sha256:" + os.environ["NATIVE_DIGEST_" + arch],
            "receipt_sha256": os.environ["NATIVE_RECEIPT_" + arch],
            "name": artifact_name("native", tag, platform),
        }
    native_downloads(tar_root, native_root, tag, json.dumps(artifacts))
    target = native_root / artifacts[platform]["name"]
    STORE = Layout(target / "staging")
    audit_receipt = json.loads((target / "native-receipt.json").read_bytes())
    routes = routes_from(audit_receipt["oci"], platform)
    key = subprocess.check_output(["openssl", "genpkey", "-algorithm", "ed25519"])
    prod_anchor, trial_anchor = approved_anchor(), derive_public_key(key)
    staged = WORK / "fixture-signed"
    with patch("release_bundle.approved_anchor", return_value=trial_anchor):
        seal(PROOF, tag, native_root, staged, key, artifacts)
    receipt = json.loads((staged / "signed-release.json").read_bytes())
    signed = SignedRelease(staged, tag, receipt, receipt["assets"], receipt["bundle_sha256"])

    print("Fixture signing anchor SHA-256", sha256(trial_anchor), flush=True)
    return signed, artifacts, audit_receipt, routes, prod_anchor, trial_anchor


def restore(tag):
    signed, artifacts, audit_receipt, routes, prod_anchor, trial_anchor = signed_fixture(tag, "linux/arm64")
    exact_clean = acceptance.clean_install

    def clean_then_extend(engine, work, state, version, bootstrap, **kwargs):
        assert sha256(bootstrap) == acceptance.BASELINE["install.py"]
        started = time.monotonic()
        try:
            result = exact_clean(engine, work, state, version, bootstrap, **kwargs)
        except AcceptanceError as error:
            if error.code == "installer_default_preparation":
                default_preparation(engine)
            raise
        print(f"Archived baseline clean install took {time.monotonic() - started:.1f} seconds", flush=True)
        saved = state / "public/install.py"
        source = saved.read_bytes()
        expected = repr((prod_anchor.hex(),)).encode("ascii")
        fixture = repr((prod_anchor.hex(), trial_anchor.hex())).encode("ascii")
        assert source == bootstrap and source.count(expected) == 1
        saved.write_bytes(source.replace(expected, fixture, 1))
        print("Exact archived v0.1.0 install passed. Extended only the saved trust tuple for maintenance.", flush=True)
        original_install = engine.install

        def install(bootstrap, *args, **options):
            started = time.monotonic()
            if args[0] == "update":
                with candidate_registry(engine, routes):
                    result = original_install(bootstrap, *args, **options)
            else:
                result = original_install(bootstrap, *args, **options)
            print(f"Installer {args[0]} completed after {time.monotonic() - started:.1f} s", flush=True)
            return result

        engine.install = install
        return result

    real_staged = acceptance.staged_candidate

    def signed_trial(candidate, platform):
        with patch("release_acceptance.approved_anchor", return_value=trial_anchor):
            return real_staged(candidate, platform)

    with patch("release_acceptance.staged_candidate", side_effect=signed_trial), \
         patch("release_acceptance.clean_install", side_effect=clean_then_extend), \
         patch("release_host.read_core_quota", side_effect=read_and_report_quota):
        result = acceptance.restore(signed)
    result |= {"composite": tag.source, "tree": tag.tree, "policy_sha256": POLICY,
               "signed_bundle_sha256": signed.bundle_sha256, "native": artifacts,
               "fixture_anchor_sha256": sha256(trial_anchor), "baseline_assets": acceptance.BASELINE,
               "candidate_oci": audit_receipt["oci"]}
    (WORK / "restore-proof.json").write_bytes(json_bytes(result))
    print("Exact ARM64 update and cutoff restore passed", flush=True)


def report_install_status(engine, work, state):
    fields = ("status", "stage", "reason_code")
    try:
        value = acceptance.local_json(state / "install-status.json")
        print("Installer fields", {field: value[field] for field in fields
              if re.fullmatch(r"[a-z_]{1,64}", str(value.get(field)))}, flush=True)
        for phrase in (
            "prepared image unavailable", "prepared prerequisites unavailable", "mixed component release",
            "prepared component platform mismatch", "runtime prerequisite identity does not match release manifest",
            "managed dependencies did not become healthy",
        ):
            if phrase == value.get("message"):
                print("Installer reason", phrase, flush=True)
    except (OSError, ValueError, KeyError):
        pass
    data = (work / "dockerd.log").read_bytes().lower()[-512 * 1024:]
    for clue in (
        b"x509", b"404 not found", b"manifest unknown", b"dial tcp", b"connection refused",
        b"toomanyrequests", b"no space left on device", b"tls handshake timeout", b"context deadline exceeded",
        b"failed to read expected number of bytes", b"failed commit on ref",
    ):
        if clue in data:
            print("Isolated daemon diagnostic", clue.decode(), flush=True)
    containers = [json.loads(line) for line in engine.call(["ps", "-a", "--format", "{{json .}}"]).splitlines()]
    states = {"created", "running", "exited", "restarting", "dead", "paused"}
    for item in containers:
        name = item.get("Names")
        if name in {"pandbox-release-proof-mongo-1", "pandbox-release-proof-docker-proxy-1"} and item.get("State") in states:
            print("Compose dependency", name, "state", item["State"], flush=True)


def smoke(tag, platform):
    signed, artifacts, audit, routes, _, trial_anchor = signed_fixture(tag, platform)
    routes.update(proxy_routes(platform))
    exact_clean = acceptance.clean_install

    def clean_with_transport(engine, work, state, version, bootstrap, **kwargs):
        with candidate_registry(engine, routes):
            try:
                return exact_clean(engine, work, state, version, bootstrap, **kwargs)
            except AcceptanceError as error:
                report_install_status(engine, work, state)
                if error.code == "installer_default_preparation":
                    default_preparation(engine)
                raise

    with patch("release_acceptance.approved_anchor", return_value=trial_anchor), \
         patch("release_acceptance.clean_install", side_effect=clean_with_transport), \
         patch("release_host.read_core_quota", side_effect=read_and_report_quota):
        result = acceptance.smoke(signed, platform)
    result |= {"anonymous_ghcr": False, "composite": tag.source, "tree": tag.tree, "source_audit": artifacts[platform],
               "oci": audit["oci"], "transport": "loopback exact OCI fixture",
               "signed_bundle_sha256": signed.bundle_sha256}
    (WORK / "smoke-proof.json").write_bytes(json_bytes(result))
    print("Exact candidate clean install passed", platform, flush=True)


def archived_a():
    platform = "linux/arm64"
    with acceptance.host_engine(platform) as (engine, engine_id, work):
        baseline, selected = acceptance.archived_baseline(work)
        state = work / "state"
        with acceptance.route_assets(engine, work, acceptance.asset_routes(acceptance.BASELINE_VERSION, baseline)):
            with patch("release_host.read_core_quota", side_effect=read_and_report_quota):
                started = time.monotonic()
                try:
                    acceptance.clean_install(engine, work, state, acceptance.BASELINE_VERSION, baseline["install.py"],
                                             quota_reserve=1100)
                except AcceptanceError as error:
                    if error.code == "installer_default_preparation":
                        default_preparation(engine)
                    raise
                acceptance.assert_release(engine, state, platform, selected, baseline)
                print(f"Exact archived A passed clean install after {time.monotonic() - started:.1f} s."
                      f" Engine={engine_id}", flush=True)
                default_preparation(engine)


def compare_locks(tag):
    platform = "linux/arm64"
    signed, _, _, routes, _, trial_anchor = signed_fixture(tag, platform)
    baseline = {"claude": "2.1.335", "codex": "0.173.0", "github-cli": "2.106.0", "gitlab-cli": "1.134.0"}
    catalog = [{"id": tool, "version": version} for tool, version in baseline.items()]
    candidate = acceptance.release.verify_manifest(
        signed.read(acceptance.release.MANIFEST_NAME), signed.read(acceptance.release.SIGNATURES_NAME),
        [trial_anchor], tag.version, platform,
    )
    with acceptance.host_engine(platform) as (engine, _, work):
        _, prior = acceptance.archived_baseline(work)
        engine.call(["pull", "--platform", platform, prior.images["tool_worker"]], timeout=60)
        with candidate_registry(engine, routes):
            engine.call(["pull", "--platform", platform, candidate.images["tool_worker"]], timeout=60)
        for name, selected in (("A", prior), ("B", candidate)):
            reference = selected.images["tool_worker"]
            image = engine.inspect("image", reference)
            assert reference in image["RepoDigests"] and image["Architecture"] == "arm64"
            worker = engine.call(["run", "--detach", "--rm", "--entrypoint", "/bin/sh", reference, "-c", "sleep 300"]).strip()
            assert re.fullmatch(r"[a-f0-9]{64}", worker)
            print("Cold comparison starts", name, reference, flush=True)
            try:
                read_and_report_quota(engine, "container:" + worker)
                reproduce_lock(engine, worker, catalog)
            finally:
                engine.call(["rm", "--force", worker], timeout=10)
            print("Cold comparison finished", name, flush=True)


if __name__ == "__main__":
    tag = admission()
    step = sys.argv[1]
    try:
        if step == "policy":
            preflight()
        elif step in ("build", "audit"):
            {"build": build, "audit": audit}[step](tag, sys.argv[2])
        elif step == "restore":
            restore(tag)
        elif step == "smoke":
            smoke(tag, sys.argv[2])
        elif step == "a":
            archived_a()
        elif step == "compare":
            compare_locks(tag)
    except AcceptanceError as error:
        sys.exit(f"Native trial failed: {error.code}")
