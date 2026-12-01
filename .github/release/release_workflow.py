"""Run the gated steps of the protected native release workflow."""

import argparse
from dataclasses import asdict
from http.client import HTTPException
import os
from pathlib import Path
import subprocess
import sys

import release_acceptance
import release_trial
from release_build import PLATFORMS, json_bytes, write_new
from release_bundle import read_signed, seal
from release_ci import exact_ci
from release_crypto import SIGNING_SECRET, take_signing_key
from release_draft import IncompleteDraft, acceptance, draft_release, publish_release, read_proof
from release_inputs import approved_inputs, verify_sources
from release_payload import PAYLOAD_PARSE_ERRORS, sha256
from release_receipts import (
    ArtifactMetadataError, admit_native, artifact_name, job_output, job_summary, native_downloads, pin_native, verify_run,
)
from release_registry import PackageWriteRefused, promote_release, verify_promoted
from release_tag import read_tag


def write_proof(output, tag, signed, result):
    output.mkdir(mode=0o700)
    receipt = {"release": asdict(tag), "bundle_sha256": signed.bundle_sha256, **result}
    data = json_bytes(receipt)
    write_new(output / "proof.json", data)
    return sha256(data)


def draft_approval(tag, signed, evidence, draft, proof_digest):
    job_output("proof_sha256", proof_digest)
    job_summary("Draft ready for publication approval", (
        ("Tag", tag.ref), ("Commit", tag.source), ("Draft ID", draft["draft_id"]),
        ("Signed bundle SHA-256", signed.bundle_sha256),
        ("Linux amd64 smoke receipt SHA-256", evidence["smokes"]["linux/amd64"]["proof_sha256"]),
        ("Linux arm64 smoke receipt SHA-256", evidence["smokes"]["linux/arm64"]["proof_sha256"]),
        ("ARM64 restore receipt SHA-256", evidence["restore"]["proof_sha256"]),
        ("Draft proof SHA-256", proof_digest),
    ))


def perform(repo, tag, args, signing_key, token):
    if args.step == "guard":
        print(json_bytes({"release": asdict(tag), "ci": exact_ci(tag)}).decode("ascii"), end="")
        return
    if args.step == "pin-native":
        pin_native(tag, args.platform, args.input, os.environ["UPLOADED_ID"], os.environ["UPLOADED_DIGEST"])
        return
    if args.step == "admit-native":
        admit_native(tag, {
            "linux/amd64": os.environ["PANDBOX_NATIVE_AMD64"],
            "linux/arm64": os.environ["PANDBOX_NATIVE_ARM64"],
        })
        return
    if args.step in ("sign", "promote"):
        native_root = args.input / "native"
        artifacts = native_downloads(args.input / "downloads", native_root, tag,
                                     os.environ["PANDBOX_NATIVE_ADMISSION"])
    if tag.rehearsal:
        if args.step == "sign":
            release_trial.sign(native_root, args.output, tag, signing_key, artifacts)
        elif args.step == "promote":
            release_trial.promote(repo, args.input, args.work, tag, token, artifacts)
        else:
            raise ValueError("production release steps require the public release repository")
        return
    if args.step == "sign":
        job_output("receipt_sha256", seal(repo, tag, native_root, args.output, signing_key, artifacts))
        return
    signed = read_signed(args.input / artifact_name("signed", tag), tag, os.environ["PANDBOX_SIGNED_RECEIPT"])
    if args.step == "promote":
        proof = promote_release(repo, tag, signed, native_root, args.work, token, artifacts)
        write_proof(args.output, tag, signed, proof | {"anonymous_ghcr": True})
    elif args.step in ("smoke", "restore"):
        proof, _ = read_proof(args.input, tag, signed, "promoted")
        if proof.get("anonymous_ghcr") is not True:
            raise ValueError("acceptance requires confirmed anonymous promotion")
        if args.step == "smoke":
            result = release_acceptance.smoke(signed, args.platform)
        else:
            result = release_acceptance.restore(signed)
        write_proof(args.output, tag, signed, result)
    elif args.step in ("draft", "publish"):
        evidence = acceptance(args.input, tag, signed)
        inputs, digest = approved_inputs(repo, tag)
        if digest != signed.receipt["inputs_sha256"]:
            raise ValueError("approved source inputs changed before publication")
        verify_sources(tag, inputs)
        if args.step == "draft":
            draft = draft_release(repo, tag, signed, token)
            proof_digest = write_proof(args.output, tag, signed, {"acceptance": evidence, "draft": draft})
            draft_approval(tag, signed, evidence, draft, proof_digest)
        else:
            record, proof = read_proof(args.input, tag, signed, "draft")
            if proof["proof_sha256"] != os.environ["PANDBOX_DRAFT_PROOF"] or record["acceptance"] != evidence:
                raise ValueError("draft acceptance changed after approval")
            promoted, _ = read_proof(args.input, tag, signed, "promoted")
            verify_promoted(tag, signed, promoted)
            publish_release(repo, tag, signed, token, record["draft"])


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("step", choices=("guard", "pin-native", "admit-native", "sign", "promote",
                                         "smoke", "restore", "draft", "publish"))
    parser.add_argument("--input", type=Path)
    parser.add_argument("--output", type=Path)
    parser.add_argument("--work", type=Path)
    parser.add_argument("--platform", choices=PLATFORMS)
    args = parser.parse_args()
    repo = Path.cwd()
    pin_stage = "tag_verification_failed"
    try:
        signing_key = take_signing_key(os.environ) if args.step == "sign" else None
        if SIGNING_SECRET in os.environ:
            os.environ.pop(SIGNING_SECRET)
            raise ValueError("unexpected release signing secret outside the signing step")
        token = os.environ.get("GITHUB_TOKEN", "")
        tag = read_tag(repo, os.environ)
        tag.verify_live(repo)
        pin_stage = "run_verification_failed"
        verify_run(tag)
        pin_stage = "native_pin_failed"
        perform(repo, tag, args, signing_key, token)
        print(f"Release step passed: {args.step}.")
    except (IncompleteDraft, PackageWriteRefused) as error:
        sys.exit(str(error))
    except ArtifactMetadataError as error:
        sys.exit(f"Release step failed: {args.step} ({error.code}).")
    except (OSError, HTTPException, ValueError, TypeError, KeyError, subprocess.SubprocessError, *PAYLOAD_PARSE_ERRORS):
        if args.step == "pin-native":
            sys.exit(f"Release step failed: pin-native ({pin_stage}).")
        sys.exit(f"Release step failed: {args.step}.")


if __name__ == "__main__":
    os.umask(0o077)
    main()
