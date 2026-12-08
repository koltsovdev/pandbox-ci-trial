"""Build and audit an exact native release payload before exporting its bytes."""

import argparse
from dataclasses import asdict
import os
from pathlib import Path
import re
import subprocess
import sys
import tempfile
from types import SimpleNamespace
from urllib.request import ProxyHandler, build_opener

from release_artifacts import (
    archive_notices, expected_build, file_descriptor, platform_payload, proof_archive, public_bundle,
    require_component_coverage, stage_objects,
)
from release_build import (
    HTTPSRedirect, LICENSE_NAME, PLATFORMS, ROLES, assemble_platform, bounded_file, json_bytes, native_engine,
    upstream_references, write_new,
)
from release_ci import exact_ci
from release_context import materialize, source_entries
from release_inputs import approved_inputs, stage_notices, verify_sources
from release_oci_layout import MAX_JSON_BYTES, Layout, document
from release_payload import PAYLOAD_PARSE_ERRORS, PayloadScan, sha256
from release_policy import MarkerFound, read_audit_policy
from release_receipts import verify_run
from release_scanner import GITLEAKS_VERSION, scanner_pin
from release_tag import read_tag
from release_upstream import resolve_upstream
import release_trial


SCANNER_MAX_BYTES = 64 * 1024 * 1024
SECRET = "PANDBOX_RELEASE_AUDIT_POLICY"


def scanner_archive(output):
    name, expected = scanner_pin()
    opener = build_opener(ProxyHandler({}), HTTPSRedirect())
    with opener.open(f"https://github.com/gitleaks/gitleaks/releases/download/v{GITLEAKS_VERSION}/{name}",
                     timeout=30) as response:
        data = response.read(SCANNER_MAX_BYTES + 1)
    if len(data) > SCANNER_MAX_BYTES or sha256(data) != expected:
        raise ValueError("scanner download differed from its pinned digest")
    write_new(output, data)


def build(repo, tag, platform, work, builder):
    if not re.fullmatch(r"[a-z0-9][a-z0-9-]{0,63}", builder or ""):
        raise ValueError("invalid native release builder name")
    ci = exact_ci(tag)
    inputs, input_digest = approved_inputs(repo, tag)
    verify_sources(tag, inputs)
    work.mkdir(mode=0o700)
    stage_notices(tag, inputs[platform], work / "notices")
    source = SimpleNamespace(root=tag.source, tree=tag.tree, version=tag.version)
    entries = source_entries(repo, tag.tree)

    def observe():
        return native_engine(platform, linux_host=True)

    with (work / "native-build.log").open("xb") as log:
        receipt = assemble_platform(repo, source, entries, platform, work / "notices", work / "native",
                                    builder, observe, observe(), asdict(tag), log=log)
    evidence = {"ci": ci, "inputs_sha256": input_digest, "build_sha256": sha256(json_bytes(receipt))}
    write_new(work / "build-evidence.json", json_bytes(evidence))


def audit(repo, tag, platform, work, output, secret):
    policy = read_audit_policy(secret)
    inputs, input_digest = approved_inputs(repo, tag)
    verify_sources(tag, inputs)
    source = SimpleNamespace(root=tag.source, tree=tag.tree, version=tag.version, purpose="publication")
    entries = source_entries(repo, tag.tree)
    native = work / "native"
    raw_build = bounded_file(native / "build-receipt.json", MAX_JSON_BYTES)
    receipt = document(raw_build)
    evidence = document(bounded_file(work / "build-evidence.json", MAX_JSON_BYTES))
    if (receipt["producer"] != asdict(tag) or evidence["inputs_sha256"] != input_digest
            or evidence["build_sha256"] != sha256(raw_build)):
        raise ValueError("native build differs from the admitted release")
    with tempfile.TemporaryDirectory(prefix="payload-audit-", dir=work) as scratch_path:
        scratch = Path(scratch_path)
        tree = scratch / "source"
        materialize(repo, entries, tree)
        policy.require_source(tree, entries)
        context = materialize(repo, entries, scratch / "context", production=True)
        references = upstream_references(tree)
        leaves = expected_build(receipt, source, platform, sha256(json_bytes(context)), references)
        upstream = resolve_upstream(references, platform)
        stores = {role: Layout(native / "layouts" / role) for role in ROLES}
        scanner = scratch / "gitleaks.tar.gz"
        scanner_archive(scanner)
        candidate = scratch / "audited"
        candidate.mkdir(mode=0o700)

        with PayloadScan(scanner, (tree / LICENSE_NAME).read_bytes(), audit_rules=policy.payload_rules) as scan:
            images, refs, inventory, notes = platform_payload(stores.__getitem__, leaves, platform, source,
                                                               tree, receipt, scan, {}, upstream)
            if any(sha256(notes[role]) != inputs[platform]["notices"][role]["sha256"] for role in ROLES):
                raise ValueError("image notices differ from the approved release inputs")
            components = inputs[platform]["components"]
            require_component_coverage(components, inventory)
            notices = archive_notices(notes)
            archive = candidate / f"pandbox-{tag.version}-{platform.replace('/', '-')}.tar.gz"
            entry = public_bundle.public_package(tree, archive, tag.version, tag.source, platform, refs,
                                                 notices=notices)
            proof_archive(archive, entry, tree, source, platform, scan, notices)
            scan.finish()

        stage_objects(native, candidate / "staging", leaves, platform)
        audit_receipt = {
            "schema": 1, "platform": platform, "release": asdict(tag),
            "inputs_sha256": input_digest, "ci": evidence["ci"],
            "policy_sha256": policy.sha256, "scanner_sha256": scanner_pin()[1],
            "qualification_sha256": sha256(json_bytes(components)),
            "payload_sha256": sha256(json_bytes(inventory)),
            "installer": entry, "oci": {role: images[role].closure() for role in ROLES},
        }
        write_new(candidate / "native-receipt.json", json_bytes(audit_receipt))
        write_new(candidate / "notices.json", json_bytes({
            role: file_descriptor(f"{role}.txt", notes[role]) for role in ROLES
        }))
        if output.exists() or output.is_symlink():
            raise ValueError("native audit output already exists")
        tag.verify_live(repo)
        candidate.rename(output)


def main():
    secret = os.environ.pop(SECRET, "")
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("step", choices=("build", "audit"))
    parser.add_argument("--platform", choices=PLATFORMS, required=True)
    parser.add_argument("--work", type=Path, required=True)
    parser.add_argument("--builder")
    parser.add_argument("--output", type=Path)
    args = parser.parse_args()
    repo = Path.cwd()
    try:
        tag = read_tag(repo, os.environ)
        tag.verify_live(repo)
        verify_run(tag)
        if args.step == "build":
            if tag.rehearsal:
                release_trial.build(tag, args.platform, args.work, args.builder)
            else:
                build(repo, tag, args.platform, args.work, args.builder)
        elif args.output is None:
            raise ValueError("the audit requires an output directory")
        elif tag.rehearsal:
            release_trial.audit(tag, args.platform, args.work, args.output, secret, scanner_archive)
        else:
            audit(repo, tag, args.platform, args.work, args.output, secret)
    except MarkerFound:
        sys.exit("Release payload audit refused.")
    except (OSError, ValueError, TypeError, KeyError, subprocess.SubprocessError, *PAYLOAD_PARSE_ERRORS):
        sys.exit(f"Release native step failed: {args.step}.")


if __name__ == "__main__":
    os.umask(0o077)
    main()
