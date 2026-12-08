"""Scan exact release bytes with the pinned offline secret scanner."""

from dataclasses import dataclass
import hashlib
import io
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import tarfile


RULE = re.compile(r'[a-zA-Z0-9][a-zA-Z0-9_-]{0,95}')
PROJECTION_HEADER = b'Text projection\n'.ljust(512, b'\n')
GITLEAKS_VERSION = "8.30.0"
GITLEAKS_ARCHIVES = {
    ("Linux", "aarch64"): ("arm64", "b4cbbb6ddf7d1b2a603088cd03a4e3f7ce48ee7fd449b51f7de6ee2906f5fa2f"),
    ("Linux", "x86_64"): ("x64", "79a3ab579b53f71efd634f3aaf7e04a0fa0cf206b7ed434638d1547a2470a66e"),
}
GITLEAKS_FINDINGS = 10


class ScannerError(ValueError):
    pass


def scanner_pin():
    platform = os.uname()
    pin = GITLEAKS_ARCHIVES.get((platform.sysname, platform.machine))
    if pin is None:
        raise ScannerError("unsupported scanner platform")
    architecture, digest = pin
    return f"gitleaks_{GITLEAKS_VERSION}_linux_{architecture}.tar.gz", digest


def extract_scanner(archive, directory):
    _, expected_digest = scanner_pin()
    data = archive.read_bytes()
    if hashlib.sha256(data).hexdigest() != expected_digest:
        raise ScannerError("scanner archive SHA-256 mismatch")
    binary = directory / "gitleaks"
    with tarfile.open(fileobj=io.BytesIO(data), mode="r:gz") as package:
        member = package.getmember("gitleaks")
        if not member.isfile():
            raise ScannerError("invalid scanner archive")
        with package.extractfile(member) as source, binary.open("xb") as destination:
            shutil.copyfileobj(source, destination)
    binary.chmod(0o700)
    return binary


def run_gitleaks(binary, directory, arguments, source=None):
    # Use the rules embedded in the pinned binary. No candidate config, ignore
    # file, allow comments, environment, path, or Git data reaches Gitleaks.
    config = directory / "rules.toml"
    config.write_text("[extend]\nuseDefault = true\n", encoding="utf-8")
    result = subprocess.run(
        [str(binary), *arguments, "--config", str(config), "--gitleaks-ignore-path", str(directory),
         "--ignore-gitleaks-allow", "--no-banner", "--no-color", "--report-path", "-",
         "--log-level", "debug", "--exit-code", str(GITLEAKS_FINDINGS)],
        stdin=source, stdout=subprocess.PIPE, stderr=subprocess.PIPE,
        cwd=directory, env={"HOME": str(directory)}, timeout=120,
    )
    # The pinned stdin scanner can return zero for unsupported binary inputs.
    # Keep its diagnostics private and refuse a skip as a scan result.
    if b"skipping binary file" in result.stderr:
        raise ScannerError("secret scanner skipped a binary object")
    return result


@dataclass(frozen=True)
class ScanObject:
    path: str
    digest: str
    is_path: bool = False


def secret_findings(binary, scratch, inputs, objects, fingerprints, *, verify_match=None):
    result = run_gitleaks(binary, scratch, ['dir', str(inputs), '--report-format', 'json'])
    # Only this process sees unredacted output, to hash the exact matched value.
    # Never persist the report or print it, including on malformed output.
    report = json.loads(result.stdout or b'[]')
    if (result.returncode, bool(report)) not in ((0, False), (GITLEAKS_FINDINGS, True)):
        raise ValueError('unconfirmed secret scan')
    if not isinstance(report, list):
        raise ValueError('invalid secret report')
    for match in report:
        rule = match['RuleID']
        value = match['Secret'].encode('utf-8')
        item = objects[Path(match['File']).name]
        if not RULE.fullmatch(rule) or not value:
            raise ValueError('invalid secret finding')
        if not item.is_path and (item.path, rule, hashlib.sha256(value).hexdigest()) in fingerprints:
            continue
        if verify_match is not None and not verify_match(item, rule, value, match['Match'].encode('utf-8')):
            continue
        yield 'gitleaks-' + rule, item.digest


def add_input(inputs, objects, item, text):
    if b'\0' in text:
        raise ValueError('unsupported binary source object')
    text.decode('utf-8')
    identity = str(len(objects))
    # Gitleaks v8.30.0 sniffs the first chunk even for our UTF-8 projections.
    # Keep the beginning through fixed-offset signatures (such as tar) neutral.
    with (inputs / identity).open('xb') as target:
        target.write(PROJECTION_HEADER)
        target.write(text)
    objects[identity] = item
