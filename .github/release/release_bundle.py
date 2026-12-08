"""Seal and re-verify the exact installer bundle used by acceptance and publication."""

from dataclasses import asdict, dataclass
import json
from pathlib import Path
import tempfile

from release_artifacts import file_descriptor
from release_build import PLATFORMS, bounded_file, json_bytes, write_new
from release_context import SOURCE_URL
from release_crypto import approved_anchor, bootstrap, sign_bytes
from release_oci_layout import MAX_JSON_BYTES, document
from release_payload import sha256
from release_receipts import admit_artifact, read_native
from release_inputs import approved_inputs, verify_sources
import public_release as release


RECEIPT = "signed-release.json"
BOOTSTRAP = "install.py"


def bundle_digest(tag, assets):
    binding = {
        "source": {"commit": tag.source, "tree": tag.tree, "url": SOURCE_URL, "ref": "refs/heads/main"},
        "tag": {"ref": tag.ref, "object": tag.tag_object},
        "assets": assets,
    }
    return sha256(json.dumps(binding, sort_keys=True, separators=(",", ":")).encode("ascii"))


@dataclass(frozen=True)
class SignedRelease:
    root: Path
    tag: object
    receipt: dict
    assets: dict
    bundle_sha256: str

    def read(self, name):
        item = self.assets[name]
        data = bounded_file(self.root / name, release.MAX_ARCHIVE_BYTES)
        if file_descriptor(name, data) != item:
            raise ValueError("signed asset differs from its release receipt")
        return data

    @property
    def body(self):
        return f"Pandbox {self.tag.version}\n\nSigned release bundle SHA-256: `{self.bundle_sha256}`"


def seal(repo, tag, native_root, output, key, artifacts):
    values, admissions, directories = {}, {}, {}
    inputs, input_digest = approved_inputs(repo, tag)
    verify_sources(tag, inputs)
    for platform in PLATFORMS:
        directory, receipt, admission = read_native(native_root, tag, platform, artifacts[platform])
        if receipt["inputs_sha256"] != input_digest:
            raise ValueError("audited release differs from approved inputs")
        values[platform], admissions[platform], directories[platform] = receipt, admission, directory
    for key_name in ("policy_sha256", "ci"):
        if values[PLATFORMS[0]][key_name] != values[PLATFORMS[1]][key_name]:
            raise ValueError("native platforms do not agree on release verification")

    manifest = json_bytes({
        "schema": 1, "version": tag.version, "source_sha": tag.source,
        "platforms": {platform: values[platform]["installer"] for platform in PLATFORMS},
    })
    anchor = approved_anchor()
    envelope = sign_bytes(manifest, key, anchor)
    output.mkdir(mode=0o700)
    for name, data in ((release.MANIFEST_NAME, manifest), (release.SIGNATURES_NAME, envelope)):
        write_new(output / name, data)
    bootstrap(output / BOOTSTRAP, anchor)
    archives = []
    for platform in PLATFORMS:
        selected = release.verify_manifest(manifest, envelope, [anchor], tag.version, platform)
        archive = selected.archive_name
        write_new(output / archive, bounded_file(directories[platform] / archive, selected.archive_size))
        release.verify_archive(selected, output / archive)
        archives.append(archive)
    assets = {
        name: file_descriptor(name, bounded_file(output / name, release.MAX_ARCHIVE_BYTES))
        for name in (BOOTSTRAP, release.MANIFEST_NAME, release.SIGNATURES_NAME, *archives)
    }
    receipt = {"schema": 1, "release": asdict(tag), "inputs_sha256": input_digest, "native": admissions,
               "assets": assets, "bundle_sha256": bundle_digest(tag, assets)}
    tag.verify_live(repo)
    data = json_bytes(receipt)
    write_new(output / RECEIPT, data)
    return sha256(data)


def read_signed(root, tag, receipt_sha256):
    admit_artifact(tag, "signed")
    data = bounded_file(root / RECEIPT, MAX_JSON_BYTES)
    if sha256(data) != receipt_sha256:
        raise ValueError("signed bundle receipt differs from the recorded signing output")
    value = document(data)
    if (value["schema"] != 1 or value["release"] != asdict(tag)
            or set(value["native"]) != set(PLATFORMS)):
        raise ValueError("signed bundle receipt does not belong to this release attempt")
    assets = value["assets"]
    if bundle_digest(tag, assets) != value["bundle_sha256"]:
        raise ValueError("signed bundle receipt digest differs")
    signed = SignedRelease(root, tag, value, assets, value["bundle_sha256"])
    manifest, envelope = signed.read(release.MANIFEST_NAME), signed.read(release.SIGNATURES_NAME)
    anchor = approved_anchor()
    archives = []
    for platform in PLATFORMS:
        selected = release.verify_manifest(manifest, envelope, [anchor], tag.version, platform)
        if selected.source_sha != tag.source:
            raise ValueError("signed manifest source differs from the tag")
        archive = selected.archive_name
        signed.read(archive)
        release.verify_archive(selected, root / archive)
        archives.append(archive)
    if set(assets) != {BOOTSTRAP, release.MANIFEST_NAME, release.SIGNATURES_NAME, *archives}:
        raise ValueError("signed bundle asset list differs")
    with tempfile.TemporaryDirectory(prefix="verified-release-bootstrap-") as temp:
        rebuilt = Path(temp) / BOOTSTRAP
        bootstrap(rebuilt, anchor)
        if rebuilt.read_bytes() != signed.read(BOOTSTRAP):
            raise ValueError("signed bootstrap differs from the approved installer")
    return signed
