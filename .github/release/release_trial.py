"""Exercise the release job boundaries with tiny native images in the trial repository."""

from dataclasses import asdict
import subprocess

from release_build import CORE, PLATFORMS, bounded_file, json_bytes, native_engine, write_new
from release_crypto import approved_anchor, derive_public_key, sign_bytes
from release_oci_layout import Descriptor, IMAGE_TYPES, Layout, MAX_JSON_BYTES, copy_verified, document, read_image, verify_image
from release_payload import PayloadScan
from release_policy import read_audit_policy
from release_receipts import admit_artifact, read_native_receipt
from release_registry import Registry
import public_release as release


REGISTRY_TARGET = "ghcr.io/koltsovdev/pandbox-ci-trial/release-fixture"


def require_trial(tag):
    if not tag.rehearsal:
        raise ValueError("infrastructure rehearsal requires the isolated trial repository")


def build(tag, platform, work, builder):
    require_trial(tag)
    engine = native_engine(platform, linux_host=True)
    work.mkdir(mode=0o700)
    context = work / "context"
    context.mkdir(mode=0o700)
    write_new(context / "proof.txt", f"Native release infrastructure proof for {platform}.\n".encode())
    write_new(context / "Dockerfile", b"FROM scratch\nCOPY proof.txt /proof.txt\n")
    with (work / "build.log").open("xb") as log:
        subprocess.run(
            ["docker", "buildx", "build", "--builder", builder, "--platform", platform,
             "--provenance=false", "--sbom=false", "--output", f"type=oci,dest={work / 'layout'},tar=false",
             str(context)], stdin=subprocess.DEVNULL, stdout=log, stderr=subprocess.STDOUT, check=True, timeout=600,
        )
    if native_engine(platform, linux_host=True) != engine:
        raise ValueError("infrastructure trial Engine changed")


def audit(tag, platform, work, output, secret, scanner_archive):
    require_trial(tag)
    policy = read_audit_policy(secret)
    scanner = work / "gitleaks.tar.gz"
    scanner_archive(scanner)
    store = Layout(work / "layout")
    leaf = store.leaf()
    with PayloadScan(scanner, (CORE / "LICENSE").read_bytes(), audit_rules=policy.payload_rules) as scan:
        image = verify_image(store, leaf, platform, scan, lambda _: False, {})
        scan.finish()
    output.mkdir(mode=0o700)
    (output / "blobs/sha256").mkdir(parents=True)
    for item in (image.manifest, image.config, *image.layers):
        with (output / item.object_key).open("xb") as stream:
            copy_verified(store, item, stream, manifest=item == leaf)
    write_new(output / "oci-layout", b'{"imageLayoutVersion":"1.0.0"}\n')
    write_new(output / "index.json", json_bytes({
        "schemaVersion": 2, "manifests": [
            leaf.json() | {"annotations": {"org.opencontainers.image.ref.name": "fixture"}},
        ],
    }))
    write_new(output / "native-receipt.json", json_bytes({
        "release": asdict(tag), "platform": platform, "oci": image.closure(), "policy_sha256": policy.sha256,
    }))


def native(root, tag, platform, artifact):
    directory, receipt = read_native_receipt(root, tag, platform, artifact)
    store = Layout(directory)
    leaf = Descriptor.parse(receipt["oci"]["manifest"], IMAGE_TYPES, MAX_JSON_BYTES)
    image = read_image(store, leaf, platform)
    if image.closure() != receipt["oci"] or store.leaf() != leaf:
        raise ValueError("infrastructure trial closure changed")
    for item in image.layers:
        copy_verified(store, item)
    return directory, leaf, artifact


def sign(root, output, tag, key, artifacts):
    require_trial(tag)
    anchor = derive_public_key(key)
    if anchor == approved_anchor():
        raise ValueError("the production signing anchor cannot be used for the infrastructure trial")
    receipt = {"release": asdict(tag), "native": {
        platform: native(root, tag, platform, artifacts[platform])[2] for platform in PLATFORMS
    }}
    data = json_bytes(receipt)
    envelope = sign_bytes(data, key, anchor)
    output.mkdir(mode=0o700)
    write_new(output / "trial.json", data)
    write_new(output / "trial.signatures.json", envelope)
    write_new(output / "trial-anchor.der", anchor)


def promote(repo, root, scratch, tag, token, artifacts):
    require_trial(tag)
    metadata = admit_artifact(tag, "signed")
    signed = root / metadata["name"]
    data = bounded_file(signed / "trial.json", MAX_JSON_BYTES)
    receipt = document(data)
    anchor = bounded_file(signed / "trial-anchor.der", 64)
    if anchor == approved_anchor() or receipt["release"] != asdict(tag):
        raise ValueError("infrastructure signature is not bound to the trial")
    release.verify_signatures(data, bounded_file(signed / "trial.signatures.json", release.MAX_SIGNATURES_BYTES),
                              [anchor])
    scratch.mkdir(mode=0o700)
    registry = Registry(token, scratch)
    for platform in PLATFORMS:
        layout, leaf, evidence = native(root / "native", tag, platform, artifacts[platform])
        if evidence != receipt["native"][platform]:
            raise ValueError("infrastructure trial native receipt differs from signing")
        reference = REGISTRY_TARGET + "@" + leaf.digest
        if not registry.exact_manifest(reference, leaf.json()):
            tag.verify_live(repo)
            registry.copy(layout, "fixture", reference)
        if not registry.exact_manifest(reference, leaf.json()):
            raise ValueError("infrastructure trial registry readback differs")
    print("Infrastructure proof: native receipts, isolated signing and exact trial registry readback passed.")
