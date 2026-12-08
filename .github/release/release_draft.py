"""Read back an exact draft and publish it after the protected job approval."""

from dataclasses import asdict
from http.client import HTTPException
from pathlib import Path
import re
import tempfile

from release_build import PLATFORMS, bounded_file
from release_acceptance import BASELINE_SOURCE, BASELINE_VERSION
from release_draft_checks import discard_starter_assets, draft_assets, verify_draft_assets
from release_github import GitHubDrafts
from release_oci_layout import MAX_JSON_BYTES, document
from release_receipts import admit_artifact
from release_payload import sha256
import public_release as release


class IncompleteDraft(ValueError):
    def __init__(self, release_id, body):
        self.release_id = release_id
        self.body = body
        super().__init__("A stale GitHub Actions draft needs reconciliation.")


def read_proof(root, tag, signed, kind, platform=None):
    metadata = admit_artifact(tag, kind, platform)
    data = bounded_file(root / metadata["name"] / "proof.json", MAX_JSON_BYTES)
    value = document(data)
    if value.get("release") != asdict(tag) or value.get("bundle_sha256") != signed.bundle_sha256:
        raise ValueError("acceptance proof differs from the signed release")
    return value, metadata | {"proof_sha256": sha256(data)}


def acceptance(root, producers, signed):
    promoted, promotion_pin = read_proof(root, producers["promoted"], signed, "promoted")
    if promoted.get("anonymous_ghcr") is not True:
        raise ValueError("release promotion has no anonymous readback proof")
    engines, smokes = set(), {}
    for platform in PLATFORMS:
        smoke, pin = read_proof(root, producers[platform], signed, "smoke", platform)
        engine = smoke.get("engine_id")
        if (smoke.get("platform") != platform or smoke.get("result") != "pass"
                or smoke.get("clean") is not True or smoke.get("anonymous_ghcr") is not True
                or smoke.get("service_cold_pull") is not True or smoke.get("service_outage") is not True
                or not isinstance(engine, str) or not engine or engine in engines):
            raise ValueError("clean native smoke does not qualify the signed release")
        engines.add(engine)
        smokes[platform] = pin
    restore, restore_pin = read_proof(root, producers["restore"], signed, "restore")
    engine = restore.get("engine_id")
    if (restore.get("platform") != "linux/arm64" or restore.get("result") != "pass"
            or restore.get("baseline_version") != BASELINE_VERSION or restore.get("baseline_source") != BASELINE_SOURCE
            or restore.get("prior_data_restored") is not True or restore.get("later_data_excluded") is not True
            or restore.get("baseline_restored") is not True or not isinstance(engine, str) or not engine
            or engine in engines):
        raise ValueError("native restore does not qualify the signed release")
    return {"promotion": promotion_pin, "smokes": smokes, "restore": restore_pin}


def release_record(client, tag):
    if client.tag(tag.ref) != (tag.tag_object, tag.source, tag.tree):
        raise ValueError("GitHub release tag differs from the approved object")
    releases = client.releases_for_tag(tag.version)
    if not releases:
        return None
    if len(releases) != 1:
        raise ValueError("more than one GitHub release exists for the approved tag")
    draft = releases[0]
    if (type(draft.get("draft")) is not bool or draft.get("tag_name") != tag.version
            or draft.get("author", {}).get("login") != "github-actions[bot]"
            or type(draft.get("id")) is not int or draft["id"] <= 0):
        raise ValueError("GitHub release is not the expected workflow draft")
    return draft


def matching_release(client, tag, signed, *, published=False):
    draft = release_record(client, tag)
    if draft is None:
        return None
    if draft["draft"] is not (not published):
        raise ValueError("GitHub release does not have the required publication state")
    if draft.get("body") != signed.body:
        title = re.escape(f"Pandbox {tag.version}\n\nSigned release bundle SHA-256: `")
        if not published and re.fullmatch(title + r"[a-f0-9]{64}`", draft.get("body") or ""):
            raise IncompleteDraft(draft["id"], draft["body"])
        raise ValueError("GitHub release body is not the approved workflow draft")
    return draft["id"]


def checked_draft(client, tag, signed, draft_id, *, published=False):
    if matching_release(client, tag, signed, published=published) != draft_id:
        raise ValueError("authenticated draft identity changed")
    found = verify_draft_assets(client, draft_id, signed, set())
    if set(found) != set(signed.assets):
        raise ValueError("authenticated draft is missing approved assets")
    return {name: item.asset_id for name, item in found.items()}


def draft_release(repo, tag, signed, token, *, check_aliases=None):
    client = GitHubDrafts(token, tag.repository)
    if check_aliases is not None:
        check_aliases()
    try:
        draft_id = matching_release(client, tag, signed)
    except IncompleteDraft as stale:
        tag.verify_live(repo)
        if check_aliases is not None:
            check_aliases()
        listed = release_record(client, tag)
        by_id = client.read_release(stale.release_id)
        for current in (listed, by_id):
            if (not current or current.get("id") != stale.release_id or current.get("draft") is not True
                    or current.get("tag_name") != tag.version or current.get("body") != stale.body
                    or current.get("author", {}).get("login") != "github-actions[bot]"):
                raise ValueError("stale draft identity changed before deletion") from None
        client.delete_draft(stale.release_id)
        draft_id = None
    if draft_id is None:
        tag.verify_live(repo)
        if matching_release(client, tag, signed) is not None:
            raise ValueError("a draft appeared before release staging")
        draft_id = client.create_draft(tag.version, tag.source, signed.body)

    def before_asset_write(observed, *, allow_starter=False):
        tag.verify_live(repo)
        if (matching_release(client, tag, signed) != draft_id
                or draft_assets(client, draft_id, signed, allow_starter=allow_starter) != observed):
            raise ValueError("GitHub draft changed before an asset write")

    verified = set()
    existing = verify_draft_assets(client, draft_id, signed, verified, allow_starter=True)
    existing = discard_starter_assets(client, draft_id, signed, existing,
                                     lambda observed: before_asset_write(observed, allow_starter=True))
    for name in signed.assets:
        if name in existing:
            continue
        data = signed.read(name)
        before_asset_write(existing)
        client.upload_asset(draft_id, name, data)
        existing = verify_draft_assets(client, draft_id, signed, verified)
    return {"draft_id": draft_id, "assets": checked_draft(client, tag, signed, draft_id)}


def publish_release(repo, tag, signed, token, approved, *, finalize=None):
    client = GitHubDrafts(token, tag.repository)
    draft_id = approved["draft_id"]

    def check_draft(*, published=False):
        tag.verify_live(repo)
        observed = (checked_draft(client, tag, signed, draft_id, published=True) if published
                    else checked_draft(client, tag, signed, draft_id))
        if observed != approved["assets"]:
            raise ValueError("authenticated draft assets changed after approval")

    current = release_record(client, tag)
    published = current is not None and current["draft"] is False
    check_draft(published=published)
    if finalize is not None:
        finalize(check_draft)
    if not published:
        check_draft()
        try:
            client.publish(draft_id)
        except (OSError, HTTPException, ValueError):
            # A lost response does not allow a second PATCH. Authenticate the
            # exact approved release and its assets as published.
            check_draft(published=True)
    check_draft(published=True)
    with tempfile.TemporaryDirectory(prefix="release-readback-") as directory:
        root = Path(directory)
        for name, item in signed.assets.items():
            target = root / name
            release.download_release_file(tag.version, target, item["size"])
            if sha256(bounded_file(target, item["size"])) != item["sha256"]:
                raise ValueError("anonymous release asset readback differs from the approved bundle")
