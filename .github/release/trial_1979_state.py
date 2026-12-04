"""Exercise 1979 state transitions on the disposable public trial package."""

from dataclasses import replace
import json
import os
from pathlib import Path
from tempfile import TemporaryDirectory
from types import SimpleNamespace
from unittest.mock import patch

from release_artifacts import file_descriptor
from release_build import PLATFORMS
from release_bundle import SignedRelease, bundle_digest
from release_draft import acceptance, draft_release, read_proof
from release_github import GitHubDrafts
from release_host import AcceptanceError, require_core_quota
from release_payload import sha256
from release_receipts import job_output
from release_registry import PromotionError, Registry, finalize_indexes, index_manifest
from release_tag import ReleaseTag, revision
from release_workflow import producer, write_proof
from trial_1973 import PACKAGE, REPO, REPO_ID, TAG_SOURCE, TAG_TREE, fixture_layout

VERSION = "trial-1979-state-20261204"
BRANCH = "diag/1979-release-state"
TAG = "d320d4f934e6f9b196f0f17f2e705c3d83bab5c3"
INPUT = Path("evidence")
OUTPUT = Path("output")
ASSET = "release-state-trial.txt"
REPOSITORIES = {role: PACKAGE + "-" + role for role in ("manager", "tool_worker")}


class AliasTrial(Registry):
    """Use unique aliases in the one existing public trial package."""

    def __init__(self, token, work, run):
        super().__init__(token, work)
        self.run = run
        self.writes = []
        self.interrupt = False

    def alias(self, repository, ref):
        return "state-%s-%s-%s" % (self.run, repository.removeprefix(PACKAGE + "-"), ref)

    def alias_digest(self, repository, version, *, anonymous=False):
        return super().alias_digest(PACKAGE, self.alias(repository, version), anonymous=anonymous)

    def exact_manifest(self, reference, expected, *, anonymous=False, alias=None):
        if alias is not None:
            repository, digest = reference.split("@")
            if repository in REPOSITORIES.values():
                reference, alias = PACKAGE + "@" + digest, self.alias(repository, alias)
        return super().exact_manifest(reference, expected, anonymous=anonymous, alias=alias)

    def put_index(self, repository, ref, data, expected):
        if repository in REPOSITORIES.values():
            if self.interrupt and self.writes:
                raise OSError("intentional interruption after first write")
            super().put_index(PACKAGE, self.alias(repository, ref), data, expected)
            self.writes.append(repository)
        else:
            super().put_index(repository, ref, data, expected)


def admitted():
    source = revision(Path.cwd(), "HEAD")
    assert os.environ["GITHUB_REPOSITORY"] == REPO and os.environ["GITHUB_REPOSITORY_ID"] == str(REPO_ID)
    assert os.environ["GITHUB_REF"] == "refs/heads/" + BRANCH and os.environ["GITHUB_EVENT_NAME"] == "push"
    assert os.environ["GITHUB_SHA"] == source
    assert revision(Path.cwd(), "refs/tags/" + VERSION) == TAG
    assert revision(Path.cwd(), "refs/tags/" + VERSION + "^{commit}") == TAG_SOURCE
    workflow = Path(".github/workflows/trial-1979.yml")
    return ReleaseTag(REPO, REPO_ID, int(os.environ["GITHUB_RUN_ID"]), int(os.environ["GITHUB_RUN_ATTEMPT"]),
                      VERSION, TAG, source, revision(Path.cwd(), "HEAD^{tree}"), sha256(workflow.read_bytes()))


def release_tag(tag):
    return replace(tag, source=TAG_SOURCE, tree=TAG_TREE)


def sign(tag):
    data = f"Trial-only signed bundle fixture, run {tag.run_id}, attempt {tag.run_attempt}.\n".encode()
    OUTPUT.mkdir()
    (OUTPUT / ASSET).write_bytes(data)
    assets = {ASSET: file_descriptor(ASSET, data)}
    digest = bundle_digest(tag, assets)
    (OUTPUT / "proof.json").write_text(json.dumps({"sign_attempt": tag.run_attempt, "digest": digest}))
    job_output("digest", digest)
    job_output("attempt", tag.run_attempt)
    print("Trial sign fixture bundle", digest, "producer", tag.run_attempt)


def binding(tag):
    signing = producer(tag, "SIGN")
    root = INPUT / f"release-signed-{signing.run_attempt}"
    data = (root / ASSET).read_bytes()
    assets = {ASSET: file_descriptor(ASSET, data)}
    digest = bundle_digest(signing, assets)
    assert json.loads((root / "proof.json").read_bytes()) == {"sign_attempt": signing.run_attempt, "digest": digest}
    assert digest == os.environ["SIGNED_FIXTURE_DIGEST"]
    print("Admitted trial bundle", digest, "sign producer", signing.run_attempt, flush=True)
    return SignedRelease(root, signing, {}, assets, digest)


def stage_release(tag, signed, token):
    with TemporaryDirectory() as directory:
        work = Path(directory)
        registry = AliasTrial(token, work, tag.run_id)
        live = lambda: release_tag(tag).verify_live(Path.cwd())
        registry.require_write(PACKAGE, live)
        variants = {}
        for variant in ("old", "candidate"):
            leaves = {}
            for platform in PLATFORMS:
                parent = work / f"{variant}-{platform.replace('/', '-')}"
                parent.mkdir()
                layout, leaf = fixture_layout(parent, platform, f"{tag.run_id}-{tag.run_attempt}-{variant}")
                ref = PACKAGE + "@" + leaf["digest"]
                assert not registry.exact_manifest(ref, leaf, anonymous=True)
                live()
                registry.copy(layout, "fixture", ref)
                assert registry.exact_manifest(ref, leaf, anonymous=True)
                leaves[platform] = dict.fromkeys(REPOSITORIES, leaf)
                print(f"{variant} {platform} leaf {leaf['digest']} anonymously verified", flush=True)
            variants[variant] = leaves
        old, manifests = variants["old"], variants["candidate"]
        permitted, indexes = {}, {}
        for role, repository in REPOSITORIES.items():
            previous, pin = index_manifest(old, role)
            permitted[role] = pin["digest"]
            assert registry.alias_digest(repository, VERSION, anonymous=True) is None
            live()
            registry.put_index(repository, VERSION, previous, pin)
            data, pin = index_manifest(manifests, role)
            indexes[role] = pin
            if not registry.exact_manifest(PACKAGE + "@" + pin["digest"], pin, anonymous=True):
                live()
                registry.put_index(PACKAGE, pin["digest"], data, pin)
            assert registry.alias_digest(repository, VERSION, anonymous=True) == permitted[role]
            print(f"{role} index staged by digest {pin['digest']}, alias still {permitted[role]}", flush=True)
        registry.writes.clear()
        try:
            finalize_indexes(registry, REPOSITORIES, VERSION, manifests, indexes, {}, live)
        except PromotionError as error:
            assert error.code == "index_alias_admission" and not registry.writes
        else:
            raise AssertionError("unapproved old aliases passed admission")
        registry.interrupt = True
        try:
            finalize_indexes(registry, REPOSITORIES, VERSION, manifests, indexes, permitted, live)
        except PromotionError as error:
            assert error.code == "index_alias_put" and registry.writes == [REPOSITORIES["manager"]]
        else:
            raise AssertionError("interruption was not introduced")
        assert registry.alias_digest(REPOSITORIES["manager"], VERSION, anonymous=True) == indexes["manager"]["digest"]
        assert registry.alias_digest(REPOSITORIES["tool_worker"], VERSION, anonymous=True) == permitted["tool_worker"]
        registry.interrupt = False
        finalize_indexes(registry, REPOSITORIES, VERSION, manifests, indexes, permitted, live)
        assert registry.writes == list(REPOSITORIES.values())
        finalize_indexes(registry, REPOSITORIES, VERSION, manifests, indexes, permitted, live)
        assert registry.writes == list(REPOSITORIES.values())
        print("Old alias replacement, partial write recovery, anonymous readback and no-op retry passed", flush=True)
        write_proof(OUTPUT, tag, signed, {"anonymous_ghcr": True, "manifests": manifests, "indexes": indexes})
        job_output("attempt", tag.run_attempt)


def inspect_stage(tag, signed):
    staged, pin = read_proof(INPUT, producer(tag, "PROMOTE"), signed, "promoted")
    assert staged["anonymous_ghcr"] is True
    print(f"Opened staged producer {pin['name']} artifact {pin['id']} SHA-256 {pin['proof_sha256']}", flush=True)
    registry = Registry("", INPUT)
    for platform in PLATFORMS:
        leaf = staged["manifests"][platform]["manager"]
        assert registry.exact_manifest(PACKAGE + "@" + leaf["digest"], leaf, anonymous=True)
        print(f"{platform} staged digest {leaf['digest']}", flush=True)


def smoke(tag, signed, platform):
    inspect_stage(tag, signed)
    engine = SimpleNamespace(deadline=300)
    if platform == "linux/amd64" and tag.run_attempt == 1:
        with patch("release_host.read_core_quota", return_value=(0, 1000)), \
             patch("release_host.time.time", return_value=900), patch("release_host.time.monotonic", return_value=100):
            require_core_quota(engine, None, 750)
    if platform == "linux/arm64":
        with patch("release_host.read_core_quota", side_effect=[(0, 1002), (60, 4600)]) as probe, \
             patch("release_host.time.time", return_value=1000), patch("release_host.time.monotonic", return_value=100), \
             patch("release_host.time.sleep") as sleep:
            require_core_quota(engine, "trial-worker", 150)
            sleep.assert_called_once_with(3)
            assert probe.call_count == 2
            print("Quota wait and same-worker recheck recovered", flush=True)
    write_proof(OUTPUT, tag, signed, {"platform": platform, "result": "pass", "clean": True,
                                     "engine_id": "trial-smoke-" + platform, "anonymous_ghcr": True})
    job_output(platform.split("/")[1], tag.run_attempt)


def restore(tag, signed):
    from release_acceptance import BASELINE_SOURCE, BASELINE_VERSION
    inspect_stage(tag, signed)
    write_proof(OUTPUT, tag, signed, {"platform": "linux/arm64", "result": "pass",
                                     "baseline_version": BASELINE_VERSION, "baseline_source": BASELINE_SOURCE,
                                     "prior_data_restored": True, "later_data_excluded": True,
                                     "baseline_restored": True, "engine_id": "trial-restore"})
    job_output("attempt", tag.run_attempt)


def draft(tag, signed, token):
    producers = {kind: producer(tag, value) for kind, value in {
        "promoted": "PROMOTE", "linux/amd64": "SMOKE_AMD64", "linux/arm64": "SMOKE_ARM64", "restore": "RESTORE",
    }.items()}
    pins = acceptance(INPUT, producers, signed)
    print("Retained proof attempts:", {kind: item.run_attempt for kind, item in producers.items()})
    assert tag.run_attempt > signed.tag.run_attempt and len({item.run_attempt for item in producers.values()}) == 2
    public_tag = release_tag(tag)
    record = draft_release(Path.cwd(), public_tag, signed, token)
    client = GitHubDrafts(token, REPO)
    assert client.read_release(record["draft_id"])["draft"] is True
    print(f"Draft {record['draft_id']} binds original bundle {signed.bundle_sha256} to mixed-attempt proofs {pins}")


if __name__ == "__main__":
    import sys
    tag = admitted()
    step = sys.argv[1]
    if step == "sign":
        sign(tag)
    else:
        signed = binding(tag)
        try:
            if step == "promote":
                stage_release(tag, signed, os.environ["GITHUB_TOKEN"])
            elif step == "smoke":
                smoke(tag, signed, sys.argv[2])
            elif step == "restore":
                restore(tag, signed)
            elif step == "draft":
                draft(tag, signed, os.environ["GITHUB_TOKEN"])
        except AcceptanceError as error:
            sys.exit(f"Release step failed: {step} ({error.code}).")
