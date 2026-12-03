"""Run the production transport helpers only on the isolated 1973 trial."""

import os
from pathlib import Path
import subprocess
import sys
from tempfile import TemporaryDirectory
from urllib.error import HTTPError

from release_artifacts import file_descriptor
from release_build import PLATFORMS, json_bytes
from release_bundle import SignedRelease, bundle_digest
from release_draft import draft_release, matching_release, publish_release
from release_github import GitHubDrafts
from release_oci_layout import Layout, read_image
from release_payload import sha256
from release_registry import PackageWriteRefused, PromotionError, Registry
from release_tag import ReleaseTag, git
import public_release


REPO = "koltsovdev/pandbox-ci-trial"
REPO_ID = 1479775932
PACKAGE = "ghcr.io/" + REPO + "/release-fixture"
VERSION = "trial-1973-ghcr-20261203"
TAG_OBJECT = "1b1fc72dcd197b36fdf7233f26787ab458afd2b5"
TAG_SOURCE = "e457f2a13597a588dba3676d2eebec7f6095dca0"
TAG_TREE = "fb366536488d0032fb6c77740986427b9a6927b9"
WORKFLOW = ".github/workflows/trial-1973.yml"


def admitted(repo):
    if (os.environ.get("GITHUB_REPOSITORY") != REPO or os.environ.get("GITHUB_REPOSITORY_ID") != str(REPO_ID)
            or os.environ.get("GITHUB_EVENT_NAME") != "push" or os.environ.get("GITHUB_RUN_ATTEMPT") != "1"
            or os.environ.get("GITHUB_REF") != "refs/heads/diag/1973-release-api"
            or git(repo, "rev-parse", "HEAD").decode().strip() != os.environ.get("GITHUB_SHA")):
        raise ValueError("wrong trial repository, branch or attempt")
    tag = ReleaseTag(REPO, REPO_ID, int(os.environ["GITHUB_RUN_ID"]), 1, VERSION,
                     TAG_OBJECT, TAG_SOURCE, TAG_TREE, sha256((repo / WORKFLOW).read_bytes()))
    if git(repo, "cat-file", "tag", tag.tag_object).split(b"\n\n", 1)[0].splitlines()[:3] != [
        f"object {tag.source}".encode(), b"type commit", f"tag {tag.version}".encode(),
    ]:
        raise ValueError("wrong annotated trial tag")
    tag.verify_live(repo)
    return tag


class WriteReceipt:
    def __init__(self, opener):
        self.opener = opener
        self.observed = []

    def open(self, request, **options):
        method = request.get_method()
        try:
            response = self.opener.open(request, **options)
        except HTTPError as error:
            self.record(method, error.code)
            raise
        self.record(method, response.status)
        return response

    def record(self, method, status):
        if method in ("POST", "DELETE", "PUT"):
            self.observed.append((method, status))
            print(f"GHCR {method} HTTP {status}", flush=True)


def fixture_layout(work, platform, run_id):
    context = work / "context"
    context.mkdir(parents=True)
    (context / "Dockerfile").write_bytes(b"FROM scratch\nCOPY proof.txt /proof.txt\n")
    (context / "proof.txt").write_text(f"Pandbox transport trial 1973, run {run_id}, {platform}.\n")
    layout = work / "layout"
    with (work / "build.log").open("xb") as log:
        subprocess.run(
            ["docker", "buildx", "build", "--builder", os.environ["BUILDER"], "--platform", platform,
             "--provenance=false", "--sbom=false", "--output", f"type=oci,dest={layout},tar=false", str(context)],
            stdin=subprocess.DEVNULL, stdout=log, stderr=subprocess.STDOUT, check=True, timeout=180,
        )
    store = Layout(layout)
    leaf = read_image(store, store.leaf(), platform).manifest.json()
    (layout / "index.json").write_bytes(json_bytes({"schemaVersion": 2, "manifests": [
        leaf | {"annotations": {"org.opencontainers.image.ref.name": "fixture"}},
    ]}))
    return layout, leaf


def registry_trial(repo, tag, token, work):
    registry = Registry(token, work)
    writes = registry.opener = WriteReceipt(registry.opener)

    def live():
        tag.verify_live(repo)

    registry.require_write(PACKAGE, live)
    if writes.observed not in ([("POST", 202), ("DELETE", 204)], [("POST", 202), ("DELETE", 405)]):
        raise ValueError("unexpected write probe trace")
    print("Patched empty upload probe passed", flush=True)
    manifests = {}
    for platform in PLATFORMS:
        layout, leaf = fixture_layout(work / platform.replace("/", "-"), platform, tag.run_id)
        reference = PACKAGE + "@" + leaf["digest"]
        if registry.exact_manifest(reference, leaf):
            raise ValueError("trial leaf already exists")
        print(f"{platform} leaf absent before copy {leaf['digest']}", flush=True)
        live()
        registry.copy(layout, "fixture", reference)
        print(f"{platform} digest-preserving copy passed {leaf['digest']}", flush=True)
        if not registry.exact_manifest(reference, leaf, anonymous=True):
            raise ValueError("trial leaf cannot be read anonymously")
        print(f"{platform} anonymous readback passed", flush=True)
        manifests[platform] = leaf
    alias = f"transport-1973-{tag.run_id}"
    index = registry.ensure_index(PACKAGE, alias, manifests, live)
    if writes.observed[-1] != ("PUT", 201):
        raise ValueError("trial index was not newly written")
    print(f"Index {alias} anonymous readback passed {index['digest']}", flush=True)


def release_trial(repo, tag, token, work):
    client = GitHubDrafts(token, REPO)
    if client.tag(tag.ref) != (tag.tag_object, tag.source, tag.tree) or client.releases_for_tag(tag.version):
        raise ValueError("trial tag differs or already has a release")
    print(f"Pre-existing annotated tag {tag.tag_object} peels to {tag.source}", flush=True)
    asset_name = "transport-proof.txt"
    data = f"Pandbox transport trial 1973, run {tag.run_id}.\n".encode()
    (work / asset_name).write_bytes(data)
    assets = {asset_name: file_descriptor(asset_name, data)}
    signed = SignedRelease(work, tag, {}, assets, bundle_digest(tag, assets))
    receipt = draft_release(repo, tag, signed, token)
    print(f"Actions draft verified {receipt['draft_id']}, asset SHA-256 {sha256(data)}", flush=True)
    public_release.RELEASES_URL = f"https://github.com/{REPO}/releases/download"
    publish_release(repo, tag, signed, token, receipt)
    if matching_release(client, tag, signed, published=True) != receipt["draft_id"]:
        raise ValueError("the public trial release ID differs from the authenticated draft")
    print(f"Published the same release {receipt['draft_id']} and verified anonymous asset SHA-256 {sha256(data)}",
          flush=True)


def main():
    repo = Path.cwd()
    token = os.environ["GITHUB_TOKEN"]
    try:
        tag = admitted(repo)
        with TemporaryDirectory(prefix="pandbox-1973-") as work:
            {"registry": registry_trial, "release": release_trial}[sys.argv[1]](repo, tag, token, Path(work))
    except (PromotionError, PackageWriteRefused) as error:
        sys.exit(str(error))
    except (OSError, ValueError, TypeError, KeyError, subprocess.SubprocessError):
        sys.exit("Trial transport check failed. See the final completed step.")


if __name__ == "__main__":
    main()
