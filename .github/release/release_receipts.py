"""Admit artifacts and exact native payloads from their Actions attempts."""

from contextlib import ExitStack
from dataclasses import asdict, replace
from hashlib import file_digest
from http.client import HTTPException
import json
import os
from pathlib import Path
import shutil
import stat
import time
from urllib.parse import urlencode
from zipfile import BadZipFile, ZIP_DEFLATED, ZIP_STORED, ZipFile

from release_build import PLATFORMS, REPOSITORIES, ROLES, bounded_file
from release_ci import github_json
from release_context import valid_path
from release_inputs import SHA256
from release_oci_layout import Descriptor, IMAGE_TYPES, Layout, MAX_JSON_BYTES, copy_verified, document, read_image
from release_payload import sha256
from release_tag import NUMBER, WORKFLOW
import public_release


MAX_NATIVE_ZIP_BYTES = 3 * 1024 * 1024 * 1024
MAX_NATIVE_ZIP_ENTRIES = 1024
ARTIFACT_VISIBILITY_SECONDS = 45
ARTIFACT_POLL_SECONDS = 2


class ArtifactMetadataError(ValueError):
    def __init__(self, code, message):
        self.code = code
        super().__init__(message)


def artifact_name(kind, tag, platform=None):
    suffix = "-" + platform.replace("/", "-") if platform else ""
    return f"release-{kind}{suffix}-{tag.run_attempt}"


def native_producer(tag, platform, name):
    if isinstance(name, str):
        _, _, attempt = name.rpartition("-")
        if NUMBER.fullmatch(attempt) and int(attempt) <= tag.run_attempt:
            producing = replace(tag, run_attempt=int(attempt))
            if name == artifact_name("native", producing, platform):
                return producing
    raise ValueError("invalid native producer attempt")


def run_path(tag):
    return f"/repos/{tag.repository}/actions/runs/{tag.run_id}"


def verify_run(tag):
    result = github_json(f"{run_path(tag)}/attempts/{tag.run_attempt}", os.environ.get("GITHUB_TOKEN"))
    if (result.get("id") != tag.run_id or result.get("run_attempt") != tag.run_attempt
            or result.get("head_sha") not in (tag.source, tag.tag_object)
            or (result.get("repository") or {}).get("id") != tag.repository_id
            or (result.get("head_repository") or {}).get("id") != tag.repository_id
            or result.get("path") != WORKFLOW or result.get("event") != "push"):
        raise ValueError("release run differs from the protected tag attempt")


def admit_artifact(tag, kind, platform=None, *, timeout=30, expected_id=None):
    name = artifact_name(kind, tag, platform)
    query = urlencode({"name": name, "per_page": 10})
    try:
        result = github_json(f"{run_path(tag)}/artifacts?{query}", os.environ.get("GITHUB_TOKEN"), timeout=timeout)
    except (OSError, HTTPException):
        raise ArtifactMetadataError("artifact_lookup_failed", "release artifact metadata lookup failed") from None
    except ValueError:
        raise ArtifactMetadataError("artifact_metadata_invalid", "release artifact metadata is invalid") from None
    artifacts = result.get("artifacts") if isinstance(result, dict) else None
    if not isinstance(artifacts, list):
        raise ArtifactMetadataError("artifact_metadata_invalid", "release artifact metadata is invalid")
    count = result.get("total_count", len(artifacts))
    if type(count) is not int or count < len(artifacts):
        raise ArtifactMetadataError("artifact_metadata_invalid", "release artifact count is invalid")
    if count > 1:
        raise ArtifactMetadataError("artifact_ambiguous", "release artifact is ambiguous")
    if not artifacts:
        raise ArtifactMetadataError("artifact_not_listed", "release artifact is not listed")
    artifact = artifacts[0]
    if not isinstance(artifact, dict):
        raise ArtifactMetadataError("artifact_metadata_invalid", "release artifact metadata is invalid")
    run = artifact.get("workflow_run")
    if (artifact.get("name") != name or artifact.get("expired") is not False
            or type(artifact.get("id")) is not int or artifact["id"] <= 0
            or not isinstance(run, dict) or run.get("id") != tag.run_id or run.get("repository_id") != tag.repository_id
            or run.get("head_repository_id") != tag.repository_id
            or run.get("head_sha") not in (tag.source, tag.tag_object)):
        raise ArtifactMetadataError("artifact_identity_mismatch", "release artifact does not bind this repository and attempt")
    if expected_id is not None and str(artifact["id"]) != expected_id:
        raise ArtifactMetadataError("artifact_id_mismatch", "native artifact metadata differs from the upload ID")
    digest = artifact.get("digest")
    if digest is None or digest == "":
        raise ArtifactMetadataError("artifact_digest_not_listed", "release artifact digest is not listed")
    if not isinstance(digest, str) or not digest.startswith("sha256:") or not SHA256.fullmatch(digest[7:]):
        raise ArtifactMetadataError("artifact_metadata_invalid", "release artifact digest is invalid")
    return {"id": artifact["id"], "digest": digest, "name": name}


def uploaded_artifact(tag, platform, uploaded_id, uploaded_digest):
    deadline = time.monotonic() + ARTIFACT_VISIBILITY_SECONDS
    remaining = ARTIFACT_VISIBILITY_SECONDS
    while True:
        try:
            artifact = admit_artifact(tag, "native", platform, timeout=min(5, remaining), expected_id=uploaded_id)
        except ArtifactMetadataError as error:
            if error.code not in ("artifact_not_listed", "artifact_digest_not_listed"):
                raise
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                raise
            time.sleep(min(ARTIFACT_POLL_SECONDS, remaining))
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                raise
            continue
        if artifact["digest"] != "sha256:" + uploaded_digest:
            raise ArtifactMetadataError("digest_mismatch", "native artifact metadata differs from the upload digest")
        return artifact


def job_output(name, value):
    with Path(os.environ["GITHUB_OUTPUT"]).open("a", encoding="ascii") as stream:
        stream.write(f"{name}={value}\n")


def job_summary(title, fields):
    with Path(os.environ["GITHUB_STEP_SUMMARY"]).open("a", encoding="ascii") as stream:
        stream.write(f"### {title}\n\n")
        for name, value in fields:
            stream.write(f"- {name} `{value}`\n")


def pin_native(tag, platform, root, uploaded_id, uploaded_digest):
    if (not uploaded_id.isascii() or not uploaded_id.isdecimal() or not 0 < len(uploaded_id) <= 16
            or str(int(uploaded_id)) != uploaded_id or not 0 < int(uploaded_id) < 2**53
            or not SHA256.fullmatch(uploaded_digest)):
        raise ArtifactMetadataError("upload_pin_invalid", "native upload did not provide a valid ID and digest")
    artifact = uploaded_artifact(tag, platform, uploaded_id, uploaded_digest)
    raw = bounded_file(root / "native-receipt.json", MAX_JSON_BYTES)
    receipt = document(raw)
    if receipt.get("release") != asdict(tag) or receipt.get("platform") != platform:
        raise ValueError("native audit receipt differs from the completed job")
    inputs = "Infrastructure trial" if tag.rehearsal else receipt["inputs_sha256"]
    payload = "Infrastructure trial" if tag.rehearsal else receipt["payload_sha256"]
    if not tag.rehearsal and not all(SHA256.fullmatch(digest) for digest in (inputs, payload)):
        raise ValueError("native audit receipt has no reviewed input or payload binding")
    artifact["receipt_sha256"] = sha256(raw)
    pin = {"artifact": artifact, "release": asdict(tag), "platform": platform}
    job_output(platform.split("/")[1], json.dumps(pin, separators=(",", ":")))
    job_summary("Native audit ready for signing approval", (
        ("Platform", platform), ("Tag", tag.ref), ("Tag object", tag.tag_object),
        ("Commit", tag.source), ("Run and attempt", f"{tag.run_id}/{tag.run_attempt}"),
        ("Reviewed inputs SHA-256", inputs), ("Observed payload SHA-256", payload), ("Artifact ID", artifact["id"]),
        ("Artifact ZIP digest", artifact["digest"]), ("Audit receipt SHA-256", artifact["receipt_sha256"]),
    ))


def admit_native(tag, pins):
    artifacts = {}
    for platform in PLATFORMS:
        pin = document(pins[platform].encode("ascii"))
        artifact = pin["artifact"]
        producing = native_producer(tag, platform, artifact.get("name"))
        if pin.get("release") != asdict(producing) or pin.get("platform") != platform:
            raise ValueError("native approval pin differs from its producing release attempt")
        artifacts[platform] = artifact
    ids = native_ids(tag, artifacts)
    job_output("ids", ",".join(map(str, ids)))
    job_output("artifacts", json.dumps(artifacts, separators=(",", ":")))


def native_ids(tag, artifacts):
    if set(artifacts) != set(PLATFORMS):
        raise ValueError("expected both native platform artifacts")
    ids = []
    for platform, artifact in artifacts.items():
        digest = artifact["digest"]
        if (set(artifact) != {"id", "digest", "name", "receipt_sha256"}
                or type(artifact["id"]) is not int or not 0 < artifact["id"] < 2**53
                or not SHA256.fullmatch(artifact["receipt_sha256"])
                or not isinstance(digest, str) or not digest.startswith("sha256:") or not SHA256.fullmatch(digest[7:])):
            raise ValueError("invalid native artifact admission")
        native_producer(tag, platform, artifact["name"])
        ids.append(artifact["id"])
    if len(set(ids)) != len(ids):
        raise ValueError("native artifacts have duplicate IDs")
    return ids


def unpack_native(stream, output):
    try:
        with ZipFile(stream) as archive:
            members = archive.infolist()
            if (not 0 < len(members) <= MAX_NATIVE_ZIP_ENTRIES
                    or sum(member.file_size for member in members) > MAX_NATIVE_ZIP_BYTES):
                raise ValueError("native artifact exceeds its extraction budget")
            seen = set()
            output.mkdir(mode=0o700)
            for member in members:
                name = member.filename.removesuffix("/")
                mode = stat.S_IFMT(member.external_attr >> 16)
                expected_mode = stat.S_IFDIR if member.is_dir() else stat.S_IFREG
                if (not valid_path(name) or name in seen or member.orig_filename != member.filename
                        or member.flag_bits & 1 or mode not in (0, expected_mode)
                        or member.compress_type not in (ZIP_STORED, ZIP_DEFLATED)):
                    raise ValueError("invalid native artifact ZIP entry")
                seen.add(name)
                target = output / name
                if member.is_dir():
                    target.mkdir(parents=True, exist_ok=True)
                else:
                    target.parent.mkdir(parents=True, exist_ok=True)
                    with archive.open(member) as source, target.open("xb") as destination:
                        shutil.copyfileobj(source, destination)
    except BadZipFile:
        raise ValueError("invalid native artifact ZIP") from None


def native_downloads(root, output, tag, admission):
    artifacts = document(admission.encode("ascii"))
    native_ids(tag, artifacts)
    directories = {path.name: path for path in root.iterdir()}
    if (set(directories) != {artifact["name"] for artifact in artifacts.values()}
            or any(path.is_symlink() or not path.is_dir() for path in directories.values())):
        raise ValueError("the download did not return both admitted native artifacts")
    with ExitStack() as files:
        verified = {}
        for artifact in artifacts.values():
            name = artifact["name"]
            downloads = list(directories[name].iterdir())
            if len(downloads) != 1:
                raise ValueError("expected one ZIP for each admitted native artifact")
            download = downloads[0]
            if (download.is_symlink() or not download.is_file()
                    or not 0 < download.stat().st_size <= MAX_NATIVE_ZIP_BYTES):
                raise ValueError("invalid native artifact download")
            stream = files.enter_context(download.open("rb"))
            if "sha256:" + file_digest(stream, "sha256").hexdigest() != artifact["digest"]:
                raise ValueError("native artifact ZIP differs from the admitted digest")
            stream.seek(0)
            verified[name] = stream
        output.mkdir(mode=0o700)
        for name, stream in verified.items():
            unpack_native(stream, output / name)
    return artifacts


def verify_archive(root, platform, entry, tag):
    selected = public_release.platform_release(entry, tag.version, tag.source, "", platform)
    archive = root / selected.archive_name
    if archive.is_symlink():
        raise ValueError("foreign release archive path")
    public_release.verify_archive(selected, archive)
    return selected


def read_native_receipt(root, tag, platform, artifact):
    producing = native_producer(tag, platform, artifact["name"])
    directory = root / artifact["name"]
    raw = bounded_file(directory / "native-receipt.json", MAX_JSON_BYTES)
    if sha256(raw) != artifact["receipt_sha256"]:
        raise ValueError("native audit receipt differs from the pre-approval pin")
    value = document(raw)
    if value.get("platform") != platform or value.get("release") != asdict(producing):
        raise ValueError("native audit receipt does not bind this platform and tag")
    return directory, value


def read_native(root, tag, platform, artifact):
    directory, value = read_native_receipt(root, tag, platform, artifact)
    if type(value["schema"]) is not int or value["schema"] != 1 or set(value["oci"]) != set(ROLES):
        raise ValueError("native audit receipt does not cover the release closure")
    fingerprints = ("inputs_sha256", "policy_sha256", "scanner_sha256", "qualification_sha256", "payload_sha256")
    if any(not SHA256.fullmatch(value.get(key, "")) for key in fingerprints):
        raise ValueError("native audit evidence is incomplete")
    selected = verify_archive(directory, platform, value["installer"], tag)
    store = Layout(directory / "staging")
    layers = set()
    for role in ROLES:
        closure = value["oci"][role]
        leaf = Descriptor.parse(closure["manifest"], IMAGE_TYPES, MAX_JSON_BYTES)
        image = read_image(store, leaf, platform)
        if image.closure() != closure or selected.images[role] != REPOSITORIES[role] + "@" + leaf.digest:
            raise ValueError("native OCI closure differs from its audited installer")
        for layer in image.layers:
            if layer not in layers:
                copy_verified(store, layer)
                layers.add(layer)
    return directory, value, artifact
