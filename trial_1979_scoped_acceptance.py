"""Run real acceptance against the exact new composite on hosted Engines."""

from contextlib import contextmanager
from dataclasses import replace
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from ipaddress import ip_address
import json
import os
from pathlib import Path
import re
import shutil
from select import select
import socket
import ssl
import subprocess
import sys
from threading import Event, Thread
from unittest.mock import patch
from urllib.parse import unquote, urlsplit

from trial_1979_native import COMPOSITE, HERE, POLICY, PROOF, TREE, TRIAL, TRIAL_ID, TRIAL_TAG, WORK, TrialTag, revision

import release_acceptance as acceptance
from release_build import PLATFORMS, REPOSITORIES, json_bytes
from release_bundle import SignedRelease, seal
from release_crypto import approved_anchor, derive_public_key
from release_host import AcceptanceError, run, verify_engine, verify_github_dns
from release_oci_layout import Descriptor, IMAGE_TYPES, MAX_JSON_BYTES, Layout, copy_verified, read_image
from release_payload import sha256
from release_receipts import artifact_name, native_downloads
from release_registry import Registry
from release_upstream import PublicRegistry, platform_leaf


def admitted():
    assert (os.environ["GITHUB_REPOSITORY"] == TRIAL and os.environ["GITHUB_REPOSITORY_ID"] == str(TRIAL_ID)
            and os.environ["GITHUB_EVENT_NAME"] == "push"
            and os.environ["GITHUB_REF"] == "refs/heads/diag/1979-scoped-acceptance"
            and revision(HERE, "HEAD") == os.environ["GITHUB_SHA"])
    tag = TrialTag(TRIAL, TRIAL_ID, int(os.environ["BUILD_RUN_ID"]), 1, "v0.1.1",
                   os.environ["BUILD_TAG_OBJECT"], COMPOSITE, TREE,
                   sha256((PROOF / ".github/workflows/release.yml").read_bytes()))
    tag.verify_live(PROOF)
    return tag


def add_image(routes, namespace, store, image):
    for kind, descriptors in (("manifests", (image.manifest,)), ("blobs", (image.config, *image.layers))):
        for item in descriptors:
            routes[f"/v2/{namespace}/{kind}/{item.digest}"] = (store, item)


def candidate_inputs(tag):
    artifacts = {}
    for platform in PLATFORMS:
        arch = platform.split("/")[1].upper()
        artifacts[platform] = {
            "id": int(os.environ["NATIVE_ID_" + arch]),
            "digest": "sha256:" + os.environ["NATIVE_DIGEST_" + arch],
            "receipt_sha256": os.environ["NATIVE_RECEIPT_" + arch],
            "name": artifact_name("native", tag, platform),
        }
    native_root = WORK / "native-receipts"
    native_downloads(WORK / "downloads", native_root, tag, json.dumps(artifacts))
    key = subprocess.check_output(["openssl", "genpkey", "-algorithm", "ed25519"])
    anchor = derive_public_key(key)
    staged = WORK / "fixture-signed"
    with patch("release_bundle.approved_anchor", return_value=anchor):
        seal(PROOF, tag, native_root, staged, key, artifacts)
    receipt = json.loads((staged / "signed-release.json").read_bytes())
    signed = SignedRelease(staged, tag, receipt, receipt["assets"], receipt["bundle_sha256"])

    routes = {}
    audit = {}
    for platform, artifact in artifacts.items():
        target = native_root / artifact["name"]
        store = Layout(target / "staging")
        audit[platform] = json.loads((target / "native-receipt.json").read_bytes())
        with patch("release_acceptance.approved_anchor", return_value=anchor):
            _, selected = acceptance.staged_candidate(signed, platform)
        for role, closure in audit[platform]["oci"].items():
            leaf = Descriptor.parse(closure["manifest"], IMAGE_TYPES, MAX_JSON_BYTES)
            image = read_image(store, leaf, platform)
            if image.closure() != closure or selected.images[role] != REPOSITORIES[role] + "@" + leaf.digest:
                raise ValueError("trial archive, OCI closure and signed image do not match")
            namespace = REPOSITORIES[role].removeprefix("ghcr.io/")
            add_image(routes, namespace, store, image)
            print(f"Verified {platform} {namespace}@{leaf.digest}", flush=True)
    return signed, artifacts, audit, routes, anchor


def proxy_routes(routes, platform):
    namespace = "tecnativa/docker-socket-proxy"
    reference = "sha256:1f5038b54f06c3e18422902cf00ba21803d1c97805aae032e5e6673d532d3459"
    compose = (PROOF / "deploy/compose.yaml").read_text()
    assert f"ghcr.io/{namespace}:v0.5.0@{reference}" in compose
    token = Registry("", WORK).access_token(namespace, anonymous=True)
    upstream = PublicRegistry("https://ghcr.io", namespace, "Bearer " + token)
    index, contents = upstream.pinned_manifest(reference)
    leaf = platform_leaf(index, contents, platform)
    image = read_image(upstream, leaf, platform)
    store = Layout(WORK / "exact-public-proxy")
    (store.root / "blobs/sha256").mkdir(parents=True)
    for item in dict.fromkeys((index, leaf, image.config, *image.layers)):
        with (store.root / item.object_key).open("xb") as output:
            copy_verified(upstream, item, output, manifest=item in (index, leaf))
    routes[f"/v2/{namespace}/manifests/{index.digest}"] = (store, index)
    add_image(routes, namespace, store, image)


@contextmanager
def trial_registry(routes):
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
                if re.fullmatch(r"/v2/[a-z0-9./_-]+/(?:manifests|blobs)/[a-zA-Z0-9_.:-]{1,135}", path):
                    print("Trial registry request outside the audited closure", path, flush=True)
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
            if send_body and "/manifests/" in path:
                print("Trial registry served", path, flush=True)

        def do_GET(self):
            self.reply(True)

        def do_HEAD(self):
            self.reply(False)

        def log_message(self, *_):
            pass

    # Give only the trial daemon a CONNECT transport. Normal pulls tunnel to
    # their public upstream. During candidate pulls, GHCR alone uses the local
    # audited closure. No host resolver or trust files are changed.
    certificate = WORK / "trial-registry-ca.pem"
    key = WORK / "trial-registry-key.pem"
    run(["openssl", "req", "-x509", "-newkey", "rsa:2048", "-nodes", "-days", "1",
         "-subj", "/CN=ghcr.io", "-addext", "subjectAltName=DNS:ghcr.io",
         "-keyout", str(key), "-out", str(certificate)])
    trust = WORK / "trial-daemon-trust.pem"
    trust.write_bytes(Path("/etc/ssl/certs/ca-certificates.crt").read_bytes() + b"\n" + certificate.read_bytes())
    active = Event()

    class Connect(BaseHTTPRequestHandler):
        def do_CONNECT(self):
            if not re.fullmatch(r"[A-Za-z0-9.-]+:443", self.path):
                self.send_error(403)
                return
            host = self.path.removesuffix(":443")
            if host == "ghcr.io" and active.is_set():
                destination = ("127.0.0.2", registry.server_port)
            else:
                addresses = socket.getaddrinfo(host, 443, type=socket.SOCK_STREAM)
                if not addresses or any(not ip_address(row[4][0]).is_global for row in addresses):
                    self.send_error(403)
                    return
                destination = (addresses[0][4][0], 443)
            try:
                upstream = socket.create_connection(destination, timeout=15)
            except OSError:
                self.send_error(502)
                return
            with upstream:
                self.send_response(200, "Connection established")
                self.end_headers()
                peers = {self.connection: upstream, upstream: self.connection}
                try:
                    while ready := select(tuple(peers), (), (), 60)[0]:
                        for source in ready:
                            data = source.recv(64 * 1024)
                            if not data:
                                return
                            peers[source].sendall(data)
                except OSError:
                    return

        def log_message(self, *_):
            pass

    @contextmanager
    def route_candidate():
        active.set()
        try:
            yield
        finally:
            active.clear()

    with ThreadingHTTPServer(("127.0.0.2", 0), Handler) as registry, ThreadingHTTPServer(("127.0.0.1", 0), Connect) as relay:
        tls = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
        tls.load_cert_chain(certificate, key)
        registry.socket = tls.wrap_socket(registry.socket, server_side=True)
        threads = [Thread(target=server.serve_forever) for server in (registry, relay)]
        for thread in threads:
            thread.start()
        proxy = f"http://127.0.0.1:{relay.server_port}"
        popen = subprocess.Popen

        def launch(command, *args, **kwargs):
            if command[0] == "dockerd":
                kwargs["env"] = kwargs["env"] | {"HTTPS_PROXY": proxy, "SSL_CERT_FILE": str(trust)}
            return popen(command, *args, **kwargs)

        def verify_trial_engine(engine, info, platform):
            observed = info.get("HttpsProxy", info.get("HTTPSProxy"))
            if observed != proxy or info.get("HttpProxy") or info.get("HTTPProxy"):
                print(f"Trial relay identity mismatch: HTTPS present={bool(observed)}", flush=True)
                raise ValueError("isolated Engine did not retain the exact trial transport")
            try:
                verify_engine(engine, info | {"HttpsProxy": "", "HTTPSProxy": ""}, platform)
            except ValueError as error:
                print(f"Trial Engine admission: {error}", flush=True)
                raise

        try:
            with patch("release_host.subprocess.Popen", side_effect=launch), \
                 patch("release_host.verify_engine", side_effect=verify_trial_engine):
                yield route_candidate
        finally:
            for server in (registry, relay):
                server.shutdown()
            for thread in threads:
                thread.join()


def report_default_preparation(engine):
    query = """
const d = db.getSiblingDB('pandbox');
const ids = ['codex','claude','gitlab-cli','github-cli'];
const p = d.environment_profiles.findOne({_id:'default'});
const desired = p?.desired || p?.ready || {};
const version = value => typeof value === 'string' && /^[0-9]+\\.[0-9]+\\.[0-9]+$/.test(value) ? value : null;
const code = value => typeof value === 'string' && /^[a-z][a-z0-9_-]{0,63}$/.test(value) ? value : null;
const failure = value => ({stage:code(value?.stage),code:code(value?.code),
    http:Number.isInteger(value?.http_status) && value.http_status >= 100 && value.http_status <= 599 ? value.http_status : null});
const catalog = d.tool_catalogs.find({'key.component_id':{$in:ids}}).limit(12).toArray();
const artifacts = d.tool_artifacts.find({$or:[{tool:{$in:ids}},{_id:desired.workspace_build_key}]}).sort({updated_at:-1}).limit(12).toArray();
print(JSON.stringify({status:code(p?.status), stage:code(p?.work?.stage), reason:code(p?.work?.reason_code),
    frozen:(desired.tools||[]).filter(t=>ids.includes(t.id)).map(t=>({id:t.id,version:version(t.version)})),
    catalog:catalog.map(c=>({id:c.key.component_id, version:version(c.latest?.release?.version), failure:failure(c.refresh?.failure)})),
    artifacts:artifacts.map(a=>({id:ids.includes(a.tool)?a.tool:'workspace',version:version(a.version),
        status:code(a.status),stage:code(a.stage),failure:failure(a.last_failure)}))}));
"""
    try:
        worker = acceptance.running_image(engine, "tool-worker")["Id"]
        verify_github_dns(engine, worker)
        container, _ = acceptance.mongo(engine)
        raw = acceptance.mongo_command(engine, container, query)
        print("Default profile diagnostic", json.dumps(json.loads(raw)), flush=True)
    except (AcceptanceError, ValueError, subprocess.SubprocessError) as error:
        print("Default profile diagnostic unavailable", type(error).__name__, flush=True)


def exercise(tag, platform, mode):
    signed, artifacts, audit, routes, trial_anchor = candidate_inputs(tag)
    proxy_routes(routes, platform)
    exact_clean = acceptance.clean_install
    exact_candidate = acceptance.staged_candidate
    exact_assert = acceptance.assert_release
    original_anchor = approved_anchor()

    def signed_candidate(bundle, selected_platform):
        with patch("release_acceptance.approved_anchor", return_value=trial_anchor):
            return exact_candidate(bundle, selected_platform)

    def assert_live(engine, state, selected_platform, selected, assets):
        result = exact_assert(engine, state, selected_platform, selected, assets)
        worker = acceptance.running_image(engine, "tool-worker")["Id"]
        verify_github_dns(engine, worker)
        print("Verified installed release", selected.version, selected.source_sha, flush=True)
        return result

    with trial_registry(routes) as route_candidate:
        def clean(engine, work, state, version, bootstrap, **options):
            if version == tag.version:
                with route_candidate():
                    try:
                        return exact_clean(engine, work, state, version, bootstrap, **options)
                    except AcceptanceError as error:
                        if error.code == "installer_default_preparation":
                            report_default_preparation(engine)
                        raise

            assert sha256(bootstrap) == acceptance.BASELINE["install.py"]
            result = exact_clean(engine, work, state, version, bootstrap, **options)
            saved = state / "public/install.py"
            assert saved.read_bytes() == bootstrap
            old = repr((original_anchor.hex(),)).encode("ascii")
            trial = repr((original_anchor.hex(), trial_anchor.hex())).encode("ascii")
            assert bootstrap.count(old) == 1
            saved.write_bytes(bootstrap.replace(old, trial, 1))
            print("Archived A installed byte-for-byte. Added only the fixture anchor to the saved trial bootstrap.",
                  flush=True)
            install = engine.install

            def maintain(bootstrap, *args, **kwargs):
                if args[0] == "update":
                    with route_candidate():
                        return install(bootstrap, *args, **kwargs)
                return install(bootstrap, *args, **kwargs)

            engine.install = maintain
            return result

        def observe_run(command, *, env=None, timeout=60, success=True):
            if command[-1] != "https://api.github.com/rate_limit":
                return run(command, env=env, timeout=timeout, success=success)
            result = run(command, env=env, timeout=timeout, success=False)
            if result.returncode:
                # The isolated anonymous probe is the only command whose
                # diagnostics may be displayed here. Omit any URL query.
                error = result.stderr[-2500:].decode("utf-8", "replace")
                error = re.sub(r"(https?://[^?\s]+)\?[^\s]+", r"\1?[redacted]", error)
                print(f"Anonymous quota command exit={result.returncode} diagnostic={error}", flush=True)
                if success:
                    raise ValueError("hosted acceptance command failed")
            elif core := json.loads(result.stdout).get("resources", {}).get("core"):
                print(f"Anonymous core remaining={core.get('remaining')} reset={core.get('reset')}", flush=True)
            return result

        with patch("release_acceptance.clean_install", side_effect=clean), \
             patch("release_acceptance.staged_candidate", side_effect=signed_candidate), \
             patch("release_acceptance.assert_release", side_effect=assert_live), \
             patch("release_host.run", side_effect=observe_run):
            result = acceptance.smoke(signed, platform) if mode == "smoke" else acceptance.restore(signed)

    result |= {"composite": tag.source, "tree": tag.tree, "policy_sha256": POLICY, "native": artifacts,
               "signed_bundle_sha256": signed.bundle_sha256, "candidate_oci": audit[platform]["oci"],
               "fixture_anchor_sha256": sha256(trial_anchor), "oci_transport": "daemon-scoped digest registry"}
    if mode == "smoke":
        result["anonymous_ghcr"] = False
    else:
        result["baseline_assets"] = acceptance.BASELINE
    (WORK / "acceptance-proof.json").write_bytes(json_bytes(result))
    print(f"Exact {platform} {mode} passed", flush=True)


if __name__ == "__main__":
    mode, platform = sys.argv[1:]
    if mode not in ("smoke", "restore") or platform not in PLATFORMS or (mode == "restore" and platform != "linux/arm64"):
        sys.exit("unexpected trial acceptance case")
    try:
        exercise(admitted(), platform, mode)
    except AcceptanceError as error:
        sys.exit(f"Trial acceptance failed: {error.code}")
