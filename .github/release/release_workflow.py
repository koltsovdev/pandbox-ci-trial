"""Run the gated steps of the protected native release workflow."""

import argparse
from contextlib import nullcontext
from dataclasses import asdict, replace
from http.client import HTTPException
import os
from pathlib import Path
import subprocess
import sys

import release_acceptance
import release_trial
from release_build import PLATFORMS, REPOSITORIES, json_bytes, write_new
from release_bundle import read_signed, seal
from release_ci import exact_ci
from release_crypto import SIGNING_SECRET, take_signing_key
from release_draft import IncompleteDraft, acceptance, draft_release, publish_release, read_proof
from release_host import AcceptanceError, acceptance_phase
from release_inputs import approved_inputs, verify_sources
from release_payload import PAYLOAD_PARSE_ERRORS, sha256
from release_receipts import (
    ArtifactMetadataError, admit_native, artifact_name, job_output, job_summary, native_downloads, pin_native, verify_run,
)
from release_registry import (
    PackageWriteRefused, PromotionError, Registry, alias_state, finalize_indexes, old_index_digests,
    promote_release, verify_promoted,
)
from release_tag import number, read_tag


def producer(tag, name):
    attempt = number(os.environ, f"PANDBOX_{name}_ATTEMPT")
    if attempt > tag.run_attempt:
        raise ValueError("release artifact producer attempt is in the future")
    return replace(tag, run_attempt=attempt)


def write_proof(output, tag, signed, result):
    output.mkdir(mode=0o700)
    receipt = {"release": asdict(tag), "bundle_sha256": signed.bundle_sha256, **result}
    data = json_bytes(receipt)
    write_new(output / "proof.json", data)
    return sha256(data)


def draft_approval(tag, signed, evidence, draft, proof_digest):
    job_output("proof_sha256", proof_digest)
    job_output("attempt", tag.run_attempt)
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
        job_output("attempt", tag.run_attempt)
        return
    accepting = args.step in ("smoke", "restore")
    with acceptance_phase("signed_receipt") if accepting else nullcontext():
        signing = producer(tag, "SIGN")
        signed = read_signed(args.input / artifact_name("signed", signing), signing, os.environ["PANDBOX_SIGNED_RECEIPT"])
    if args.step == "promote":
        proof = promote_release(repo, tag, signed, native_root, args.work, token, artifacts)
        write_proof(args.output, tag, signed, proof | {"anonymous_ghcr": True})
        job_output("attempt", tag.run_attempt)
    elif accepting:
        with acceptance_phase("promotion_receipt"):
            proof, _ = read_proof(args.input, producer(tag, "PROMOTE"), signed, "promoted")
            if proof.get("anonymous_ghcr") is not True:
                raise ValueError("acceptance requires confirmed anonymous promotion")
        if args.step == "smoke":
            result = release_acceptance.smoke(signed, args.platform,
                                              diagnostics=args.output.with_name("acceptance-failure.json"))
        else:
            result = release_acceptance.restore(signed, diagnostics=args.output.with_name("acceptance-failure.json"))
        with acceptance_phase("write_proof"):
            write_proof(args.output, tag, signed, result)
            job_output(args.platform.split("/")[1] if args.step == "smoke" else "attempt", tag.run_attempt)
    elif args.step in ("draft", "publish"):
        producers = {"promoted": producer(tag, "PROMOTE"), "restore": producer(tag, "RESTORE"),
                     "linux/amd64": producer(tag, "SMOKE_AMD64"), "linux/arm64": producer(tag, "SMOKE_ARM64")}
        evidence = acceptance(args.input, producers, signed)
        inputs, digest = approved_inputs(repo, tag)
        if digest != signed.receipt["inputs_sha256"]:
            raise ValueError("approved source inputs changed before publication")
        verify_sources(tag, inputs)
        promoted, _ = read_proof(args.input, producers["promoted"], signed, "promoted")
        verify_promoted(tag, signed, promoted)
        indexes = promoted["indexes"]
        permitted = old_index_digests(tag)
        registry = Registry(token, signed.root)
        if args.step == "draft":
            draft = draft_release(repo, tag, signed, token, check_aliases=lambda: alias_state(
                registry, REPOSITORIES, tag.version, indexes, permitted, anonymous=True,
            ))
            proof_digest = write_proof(args.output, tag, signed, {"acceptance": evidence, "draft": draft})
            draft_approval(tag, signed, evidence, draft, proof_digest)
        else:
            record, proof = read_proof(args.input, producer(tag, "DRAFT"), signed, "draft")
            if proof["proof_sha256"] != os.environ["PANDBOX_DRAFT_PROOF"] or record["acceptance"] != evidence:
                raise ValueError("draft acceptance changed after approval")
            publish_release(repo, tag, signed, token, record["draft"], finalize=lambda check_draft: finalize_indexes(
                registry, REPOSITORIES, tag.version, promoted["manifests"], indexes, permitted, check_draft,
            ))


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
        pin_stage = "native_pin_failed" if args.step == "pin-native" else "acceptance_failed"
        perform(repo, tag, args, signing_key, token)
        print(f"Release step passed: {args.step}.")
    except (IncompleteDraft, PackageWriteRefused) as error:
        sys.exit(str(error))
    except (ArtifactMetadataError, PromotionError, AcceptanceError) as error:
        sys.exit(f"Release step failed: {args.step} ({error.code}).")
    except (OSError, HTTPException, ValueError, TypeError, KeyError, subprocess.SubprocessError, *PAYLOAD_PARSE_ERRORS):
        if args.step in ("pin-native", "smoke", "restore"):
            sys.exit(f"Release step failed: {args.step} ({pin_stage}).")
        sys.exit(f"Release step failed: {args.step}.")


if __name__ == "__main__":
    os.umask(0o077)
    main()
