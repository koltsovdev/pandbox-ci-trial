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
from release_host import AcceptanceError, host_engine, run
import release_native
from release_oci_layout import Descriptor, IMAGE_TYPES, Layout, MAX_JSON_BYTES, read_image
from release_payload import sha256
from release_receipts import artifact_name, native_downloads
from release_tag import ReleaseTag, git, revision

TRIAL = "koltsovdev/pandbox-ci-trial"
TRIAL_ID = 1479775932
TRIAL_TAG = "v0.0.0-trial-1979-3"
COMPOSITE = "3ab2ee789c80cf32658b8f13e9c5333a80becb42"
TREE = "62e9da9cb83aee203492a5c177c042e23afaa5fb"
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


def negative():
    hosts = Path("/etc/hosts")
    previous = hosts.read_bytes()
    service = ["systemctl", "show", "docker.service", "--property=MainPID", "--value"]
    daemon = subprocess.check_output(service, timeout=10)
    try:
        hosts.write_bytes(b"127.0.0.1 github.com\n" + previous)
        try:
            with host_engine("linux/arm64"):
                raise AssertionError("The old alias passed admission")
        except AcceptanceError as error:
            if error.code != "harness_github_alias_leak":
                raise
            print(f"Expected pre-daemon refusal {error.code}", flush=True)
    finally:
        hosts.write_bytes(previous)
    assert daemon == subprocess.check_output(service, timeout=10)
    print("The stock daemon PID was unchanged", flush=True)


if __name__ == "__main__":
    tag = admission()
    step = sys.argv[1]
    if step == "policy":
        preflight()
    elif step == "negative":
        negative()
    else:
        {"build": build, "audit": audit}[step](tag, sys.argv[2])
