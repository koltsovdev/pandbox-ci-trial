"""Trial-only transport and key for the exact 1979 composite."""

from contextlib import contextmanager
from dataclasses import dataclass, replace
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import os
from pathlib import Path
import shutil
import socket
import ssl
import subprocess
import sys
from threading import Thread
import time
from unittest.mock import patch

HERE = Path(__file__).resolve().parent
PROOF = HERE / "candidate"
sys.path.insert(0, str(PROOF / ".github/release"))

import release_acceptance as acceptance
from release_build import PLATFORMS, REPOSITORIES, bounded_file, json_bytes
from release_bundle import SignedRelease, seal
from release_ci import exact_ci
from release_crypto import approved_anchor, derive_public_key
from release_host import AcceptanceError, run
import release_native
from release_oci_layout import Descriptor, IMAGE_TYPES, Layout, MAX_JSON_BYTES, read_image
from release_payload import sha256
from release_receipts import artifact_name, native_downloads
from release_tag import ReleaseTag, git, revision

TRIAL = "koltsovdev/pandbox-ci-trial"
TRIAL_ID = 1479775932
TRIAL_TAG = "v0.0.0-trial-1979-1"
COMPOSITE = "e3429112f654f5826fd867c1db6eecabd6c4cd2e"
TREE = "0537608bebc7c61aa463af3c22817b5fb368ecde"
FROZEN = "30a629704eba8dc168a9f3888031c355d0a0d685"
POLICY = "a2bcc0f89f82ce7aa1accc20591ed4b25d1d484474840728c04a985e356134d6"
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
    ref = "refs/tags/" + TRIAL_TAG
    assert os.environ["GITHUB_REPOSITORY"] == TRIAL and os.environ["GITHUB_REPOSITORY_ID"] == str(TRIAL_ID)
    assert os.environ["GITHUB_EVENT_NAME"] == "push" and os.environ["GITHUB_REF"] == ref
    assert revision(HERE, ref + "^{commit}") == revision(HERE, "HEAD")
    assert revision(PROOF, "HEAD^") == FROZEN
    tag = TrialTag(TRIAL, TRIAL_ID, int(os.environ["GITHUB_RUN_ID"]), int(os.environ["GITHUB_RUN_ATTEMPT"]),
                   "v0.1.1", revision(HERE, ref), COMPOSITE, TREE,
                   sha256((PROOF / ".github/workflows/release.yml").read_bytes()))
    tag.verify_live(PROOF)
    return tag


def preflight():
    digest = sha256(os.environ.pop(release_native.SECRET).encode())
    print("Trial audit policy SHA-256", digest, flush=True)
    if digest != POLICY:
        sys.exit("Trial audit policy differs from the approved production bytes.")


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


def routes_from(closed):
    routes = {}
    for role, closure in closed.items():
        leaf = Descriptor.parse(closure["manifest"], IMAGE_TYPES, MAX_JSON_BYTES)
        image = read_image(STORE, leaf, "linux/arm64")
        actual = image.closure()
        if actual != closure:
            raise ValueError("trial registry image differs from native audit")
        for kind, descriptors in (("manifests", [leaf]), ("blobs", [image.config, *image.layers])):
            for item in descriptors:
                ns = REPOSITORIES[role].removeprefix("ghcr.io/")
                routes[f"/v2/{ns}/{kind}/{item.digest}"] = item
    return routes


@contextmanager
def candidate_registry(engine, routes):
    class Handler(BaseHTTPRequestHandler):
        def reply(self, send_body):
            if self.path in ("/v2", "/v2/"):
                self.send_response(200)
                self.send_header("Docker-Distribution-Api-Version", "registry/2.0")
                self.send_header("Content-Length", "0")
                self.end_headers()
                return
            item = routes.get(self.path)
            if item is None:
                self.send_error(404)
                return
            with STORE.open(item) as stream:
                self.send_response(200)
                self.send_header("Docker-Distribution-Api-Version", "registry/2.0")
                self.send_header("Content-Type", item.media_type if "/manifests/" in self.path else "application/octet-stream")
                self.send_header("Docker-Content-Digest", item.digest)
                self.send_header("Content-Length", str(item.size))
                self.end_headers()
                if send_body:
                    shutil.copyfileobj(stream, self.wfile, 1024 * 1024)

        def do_GET(self):
            self.reply(True)

        def do_HEAD(self):
            self.reply(False)

        def log_message(self, *_):
            pass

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


def restore(tag):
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
    arm = native_root / artifacts["linux/arm64"]["name"]
    STORE = Layout(arm / "staging")
    audit_receipt = json.loads((arm / "native-receipt.json").read_bytes())
    routes = routes_from(audit_receipt["oci"])
    key = subprocess.check_output(["openssl", "genpkey", "-algorithm", "ed25519"])
    prod_anchor, trial_anchor = approved_anchor(), derive_public_key(key)
    staged = WORK / "fixture-signed"
    with patch("release_bundle.approved_anchor", return_value=trial_anchor):
        seal(PROOF, tag, native_root, staged, key, artifacts)
    receipt = json.loads((staged / "signed-release.json").read_bytes())
    signed = SignedRelease(staged, tag, receipt, receipt["assets"], receipt["bundle_sha256"])
    exact_clean = acceptance.clean_install

    def clean_then_extend(engine, work, state, version, bootstrap, **kwargs):
        assert sha256(bootstrap) == acceptance.BASELINE["install.py"]
        result = exact_clean(engine, work, state, version, bootstrap, **kwargs)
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

    print("Fixture signing anchor SHA-256", sha256(trial_anchor), flush=True)
    with patch("release_acceptance.staged_candidate", side_effect=signed_trial), \
         patch("release_acceptance.clean_install", side_effect=clean_then_extend):
        result = acceptance.restore(signed)
    result |= {"composite": tag.source, "tree": tag.tree, "policy_sha256": POLICY,
               "signed_bundle_sha256": signed.bundle_sha256, "native": artifacts,
               "fixture_anchor_sha256": sha256(trial_anchor), "baseline_assets": acceptance.BASELINE,
               "candidate_oci": audit_receipt["oci"]}
    (WORK / "restore-proof.json").write_bytes(json_bytes(result))
    print("Exact ARM64 update and cutoff restore passed", flush=True)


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
    except AcceptanceError as error:
        sys.exit(f"Native trial failed: {error.code}")
