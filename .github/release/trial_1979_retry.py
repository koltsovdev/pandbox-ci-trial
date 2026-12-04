"""Use the release helpers to exercise two actual failed-job reruns in the trial repository."""

from dataclasses import asdict
import json
import os
from pathlib import Path
import sys
from tempfile import TemporaryDirectory
from unittest.mock import patch

from release_build import PLATFORMS, json_bytes
from release_draft import draft_release, publish_release, read_proof
from release_github import GitHubDrafts
from release_receipts import admit_native, job_output, native_downloads, pin_native, read_native_receipt
from release_registry import PromotionError, finalize_indexes, index_manifest
from release_workflow import producer, write_proof
from trial_1973 import PACKAGE, REPO, fixture_layout
import public_release
import trial_1979_state as state

state.BRANCH = "diag/1979-retry-controls"
state.VERSION = "trial-1979-retry-20261204"
state.TAG = "fcb50599151f56194ee1fe5467c92118405c5b01"
state.REPOSITORIES = {role: PACKAGE + "-" + role for role in (
    "manager", "tool_worker", "sandbox_base", "sandbox_prerequisites",
)}
VERSION = state.VERSION
REPOSITORIES = state.REPOSITORIES


def load_native(tag):
    root = Path("native")
    pins = native_downloads(Path("downloads"), root, tag, os.environ["PANDBOX_NATIVE_ADMISSION"])
    for platform in PLATFORMS:
        _, receipt = read_native_receipt(root, tag, platform, pins[platform])
        print(f"Native {platform} producer attempt {receipt['release']['run_attempt']}, "
              f"artifact {pins[platform]['id']}, ZIP {pins[platform]['digest']}", flush=True)
    return pins


def promote(tag, signed, token, pins):
    if pins != json.loads((signed.root / "native-pins.json").read_bytes()):
        raise ValueError("promotion changed the two native outputs")
    if tag.run_attempt == 1:
        sys.exit("Trial fault: Promote stopped after admitting both native outputs")
    with TemporaryDirectory() as directory:
        work = Path(directory)
        registry = state.AliasTrial(token, work, tag.run_id)
        live = lambda: state.release_tag(tag).verify_live(Path.cwd())
        registry.require_write(PACKAGE, live)
        variants = {}
        for variant in ("old", "candidate"):
            leaves = {}
            for platform in PLATFORMS:
                layout, leaf = fixture_layout(work / variant / platform.replace("/", "-"), platform,
                                              f"retry-{tag.run_id}-{variant}")
                ref = PACKAGE + "@" + leaf["digest"]
                live()
                if not registry.exact_manifest(ref, leaf, anonymous=True):
                    registry.copy(layout, "fixture", ref)
                if not registry.exact_manifest(ref, leaf, anonymous=True):
                    raise ValueError("trial leaf did not stage by digest")
                leaves[platform] = dict.fromkeys(REPOSITORIES, leaf)
            variants[variant] = leaves
        old, manifests = variants["old"], variants["candidate"]
        permitted, indexes = {}, {}
        for role, repository in REPOSITORIES.items():
            data, previous = index_manifest(old, role)
            permitted[role] = previous["digest"]
            assert registry.alias_digest(repository, VERSION, anonymous=True) is None
            live()
            registry.put_index(repository, VERSION, data, previous)
            data, index = index_manifest(manifests, role)
            indexes[role] = index
            if not registry.exact_manifest(PACKAGE + "@" + index["digest"], index, anonymous=True):
                live()
                registry.put_index(PACKAGE, index["digest"], data, index)
        write_proof(state.OUTPUT, tag, signed, {"manifests": manifests, "indexes": indexes, "old": permitted,
                                               "native": pins, "anonymous_ghcr": True})
        job_output("attempt", tag.run_attempt)


def publish(tag, signed, token, record, promotion):
    with TemporaryDirectory() as work:
        registry = state.AliasTrial(token, Path(work), tag.run_id)
        fault = tag.run_attempt == 2
        registry.interrupt = fault
        manifest, index, old = (promotion[key] for key in ("manifests", "indexes", "old"))

        def finalize(check_draft):
            finalize_indexes(registry, REPOSITORIES, VERSION, manifest, index, old, check_draft)

        public_release.RELEASES_URL = f"https://github.com/{REPO}/releases/download"
        public_tag = state.release_tag(tag)
        exact_publish = GitHubDrafts.publish

        def lost_ack(client, draft_id):
            exact_publish(client, draft_id)
            print(f"Trial fault: discarded successful PATCH acknowledgement for draft {draft_id}", flush=True)
            raise ConnectionError("trial discarded PATCH acknowledgement")

        try:
            with patch.object(GitHubDrafts, "publish", lost_ack):
                publish_release(Path.cwd(), public_tag, signed, token, record, finalize=finalize)
        except PromotionError as error:
            if not fault or error.code != "index_alias_put" or registry.writes != [REPOSITORIES["manager"]]:
                raise
            assert registry.alias_digest(REPOSITORIES["manager"], VERSION, anonymous=True) == index["manager"]["digest"]
            for role in tuple(REPOSITORIES)[1:]:
                assert registry.alias_digest(REPOSITORIES[role], VERSION, anonymous=True) == old[role]
            print(f"Trial fault: Publish stopped after one version alias PUT. Draft {record['draft_id']}, "
                  f"bundle {signed.bundle_sha256}, alias {index['manager']['digest']}", flush=True)
            raise SystemExit(1) from None
        assert not fault and registry.writes == list(REPOSITORIES.values())[1:]
        print(f"Resumed same draft {record['draft_id']} and bundle {signed.bundle_sha256}. "
              "Retained first alias, wrote the other three, and verified public readback.", flush=True)


def main():
    tag = state.admitted()
    step = sys.argv[1]
    if step in ("produce", "pin"):
        platform = sys.argv[2]
        assert platform in PLATFORMS
        if step == "produce":
            state.OUTPUT.mkdir()
            (state.OUTPUT / "native-receipt.json").write_bytes(json_bytes({"release": asdict(tag), "platform": platform}))
        else:
            pin_native(tag, platform, state.OUTPUT, os.environ["UPLOADED_ID"], os.environ["UPLOADED_DIGEST"])
        return
    if step == "admit":
        admit_native(tag, {"linux/amd64": os.environ["PANDBOX_NATIVE_AMD64"],
                           "linux/arm64": os.environ["PANDBOX_NATIVE_ARM64"]})
        return
    if step == "sign":
        pins = load_native(tag)
        state.sign(tag)
        (state.OUTPUT / "native-pins.json").write_bytes(json_bytes(pins))
        return
    signed = state.binding(tag)
    token = os.environ["GITHUB_TOKEN"]
    if step == "promote":
        return promote(tag, signed, token, load_native(tag))
    promoted, pin = read_proof(state.INPUT, producer(tag, "PROMOTE"), signed, "promoted")
    if step == "draft":
        record = draft_release(Path.cwd(), state.release_tag(tag), signed, token)
        write_proof(state.OUTPUT, tag, signed, {"draft": record, "promoted": pin})
        job_output("attempt", tag.run_attempt)
        return
    if step == "publish":
        draft, _ = read_proof(state.INPUT, producer(tag, "DRAFT"), signed, "draft")
        assert draft["promoted"] == pin
        return publish(tag, signed, token, draft["draft"], promoted)
    raise ValueError("unexpected trial step")


if __name__ == "__main__":
    main()
