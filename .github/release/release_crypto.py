"""Create the compatible bootstrap and sign the exact manifest bytes."""

import base64
import json
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile

sys.path.insert(0, str(Path(__file__).resolve().parents[2] / "deploy"))
from release import public_bootstrap
import public_release


ANCHOR_ID = "c0a17b2f1e78cdaa29d20c71e6478b5abe68c1e00c3675c550ac43635a6b5ab2"
ANCHOR = base64.b64decode("MCowBQYDK2VwAyEAiRIEnQrUVrGnM1vkWTgCVbUiFN4Q9kNmxGimv+JgbHk=", validate=True)
MAX_KEY_BYTES = 16 * 1024
SIGNING_SECRET = "PANDBOX_RELEASE_SIGNING_KEY"


def take_signing_key(environment):
    try:
        key = environment.pop(SIGNING_SECRET, "").encode("ascii")
    except UnicodeError:
        raise ValueError("release signing requires raw multiline PEM") from None
    label = b"PRIVATE KEY"
    lines = key.splitlines()
    if (not 0 < len(key) <= MAX_KEY_BYTES or len(lines) < 3
            or lines[0] != b"-----BEGIN " + label + b"-----"
            or lines[-1] != b"-----END " + label + b"-----"):
        raise ValueError("release signing requires raw multiline PEM")
    return key


def openssl(arguments, key=None):
    # Keep the key on stdin and OpenSSL diagnostics in the signing process.
    binary = shutil.which("openssl")
    if binary is None:
        raise ValueError("release signing requires OpenSSL 3")
    input_options = {"input": key} if key is not None else {"stdin": subprocess.DEVNULL}
    try:
        result = subprocess.run(
            [binary, *arguments], **input_options, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL,
            env={"PATH": "/usr/bin:/bin", "LC_ALL": "C"}, check=True, timeout=10,
        )
    except (OSError, subprocess.SubprocessError):
        raise ValueError("OpenSSL signing operation failed") from None
    return result.stdout


def approved_anchor():
    if public_release.ed25519_key_id(ANCHOR) != ANCHOR_ID:
        raise ValueError("release anchor differs from the shipped verifier")
    return ANCHOR


def derive_public_key(key):
    if not 0 < len(key) <= MAX_KEY_BYTES:
        raise ValueError("invalid release signing secret size")
    if not openssl(["version"]).startswith(b"OpenSSL 3."):
        raise ValueError("release signing requires OpenSSL 3")
    return openssl(["pkey", "-in", "/dev/stdin", "-passin", "pass:", "-pubout", "-outform", "DER"], key)


def bootstrap(output, anchor):
    with tempfile.TemporaryDirectory(prefix="pandbox-release-anchor-") as directory:
        key = Path(directory) / "anchor.der"
        key.write_bytes(anchor)
        public_bootstrap(output, [key])


def sign_bytes(data, key, anchor):
    if derive_public_key(key) != anchor:
        raise ValueError("release key does not match the approved anchor")
    with tempfile.TemporaryDirectory(prefix="pandbox-release-manifest-") as directory:
        manifest = Path(directory) / public_release.MANIFEST_NAME
        manifest.write_bytes(data)
        signature = openssl(
            ["pkeyutl", "-sign", "-rawin", "-inkey", "/dev/stdin", "-passin", "pass:", "-in", str(manifest)], key,
        )
    entry = {"key_id": public_release.ed25519_key_id(anchor),
             "signature": base64.b64encode(signature).decode("ascii")}
    result = (json.dumps({"schema": 1, "signatures": [entry]}, sort_keys=True) + "\n").encode("utf-8")
    public_release.verify_signatures(data, result, [anchor])
    return result
