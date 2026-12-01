"""Bounded release payload adapters for the pinned offline scanner."""

import bz2
import hashlib
import io
from itertools import chain
import json
import lzma
from pathlib import Path
import re
import struct
import tarfile
import tempfile
import zlib
from zoneinfo import ZoneInfo

from release_policy import MarkerFound, finding
from release_png import projections
from release_legacy_text import CONTROL, VIM, project_legacy_text
from release_scanner import PROJECTION_HEADER, ScanObject, add_input, extract_scanner, secret_findings


REVIEWED_FINDINGS = Path(__file__).with_name("payload-fingerprints.json")
HEX_DIGEST = re.compile(r"[a-f0-9]{64}")
MAX_FILE_BYTES = 160 * 1024 * 1024
MAX_EXPANSIONS = 3
MAX_SCAN_BYTES = 4 * 1024 * 1024 * 1024
MAX_SCAN_OBJECTS = 150_000
PAYLOAD_PARSE_ERRORS = (tarfile.TarError, EOFError, zlib.error, lzma.LZMAError, struct.error, AttributeError)
BINARY_BYTES = re.compile(rb"[^\x09\x0a\x0d\x20-\x7e]+")
BINARY_PIECE_BYTES = 1024 * 1024
ELF_MACHINES = {"linux/amd64": 62, "linux/arm64": 183}
GO_MODULE_SUM = re.compile(r"h1:[A-Za-z0-9+/]{43}=")
SUPERVISOR_PATHS = ("opt/pandbox/runtime/bin/pandbox-supervisor", "opt/pandbox/runtime/bin/bash")
# Go 1.26.11 links these separate stdlib constants next to each other
# in .rodata: context's "nil key", flag's "Usage:\n", and fmt's "boolean",
# "bdoUxXv", "integer", "complex", "float32", and "float64".
SUPERVISOR_RODATA_MATCH = "09fedbd1e59d6d84c72db41cd8133ff753a6489ef79de0742c45bab8b9d1415f"
LICENSE_LOCATIONS = {"deploy/LICENSE", "usr/share/licenses/pandbox/LICENSE"}
TEXT_CODE = (".sh", ".js", ".cjs", ".mjs", ".py")
WIDE_ASCII = (
    re.compile(rb"(?:[\t\n\r\x20-\x7e]\0){4,}"),
    re.compile(rb"(?:\0[\t\n\r\x20-\x7e]){4,}"),
)
NODE_PTY = "opt/pandbox/runtime/node_modules/node-pty/"
NODE_PTY_WINDOWS = re.compile(
    r"(?:prebuilds/win32-|third_party/conpty/[\d.]+/win10-)(arm64|x64)/.+\.(?:dll|exe|node|pdb)"
)
NODE_PTY_DARWIN = re.compile(r"prebuilds/darwin-(arm64|x64)/(?:pty\.node|spawn-helper)")
NODE_GYP = "usr/lib/node_modules/npm/node_modules/node-gyp/gyp/pylib/"
VIM_SPELL = {".spl": b"VIMspell2\0", ".sug": b"VIMsug\x01"}
ICU_DATA = re.compile(r"usr/share/icu/[\d.]+/icudt\d+l\.dat")
APK_SCRIPTS = "lib/apk/db/scripts.tar"
PDB_MAGIC = b"Microsoft C/C++ MSF 7.00\r\n\x1aDS\0\0\0"
MISE_PATH = "usr/local/bin/mise"
MISE_PEM_DELIMITERS = b"".join(
    b"-----BEGIN " + label + b"----------END " + label + b"-----"
    for label in (b"RSA PRIVATE KEY", b"OPENSSH PRIVATE KEY")
)
PEM_CONTEXT_BYTES = 64


def sha256(data):
    return hashlib.sha256(data).hexdigest()


def reviewed_findings(path):
    """Load checked-in evidence for exact matches in independently verified bytes."""
    findings = {}
    for row in json.loads(path.read_bytes()):
        location, digest, rule, value, match = (row[key] for key in (
            "path", "object_sha256", "rule_id", "value_sha256", "match_sha256",
        ))
        context = row.get("context_sha256")
        key = location, "sha256:" + digest, rule, value, match
        valid_context = ((rule == "generic-api-key" and context is None)
                         or (rule == "private-key" and location == MISE_PATH
                             and match == sha256(MISE_PEM_DELIMITERS) and HEX_DIGEST.fullmatch(context or "")))
        if (not location or not valid_context or key in findings
                or not all(HEX_DIGEST.fullmatch(item) for item in (digest, value, match))
                or not row.get("upstream") or not row.get("reason")):
            raise ValueError("invalid reviewed release finding")
        findings[key] = context
    return findings


def elf_machine(data):
    # Native release executables and libraries use little-endian ELF64.
    if len(data) < 64 or data[:7] != b"\x7fELF\x02\x01\x01":
        raise ValueError("unsupported ELF payload")
    kind, machine, version = struct.unpack_from("<HHI", data, 16)
    if kind not in (1, 2, 3) or machine not in ELF_MACHINES.values() or version != 1:
        raise ValueError("unsupported ELF identity")
    return machine


def elf_rodata(data):
    # Stripped ELF still has section names. The section is used to locate an
    # exact reviewed span, while the scan itself sees the whole binary.
    offset, = struct.unpack_from("<Q", data, 40)
    stride, count, names = struct.unpack_from("<HHH", data, 58)
    if stride != 64 or not count or names >= count or offset < 64 or offset + stride * count > len(data):
        return b""

    def section(index):
        location = offset + index * stride
        name, = struct.unpack_from("<I", data, location)
        start, size = struct.unpack_from("<QQ", data, location + 24)
        return name, start, start + size

    _, start, end = section(names)
    if end > len(data):
        return b""
    strings = data[start:end]
    for index in range(count):
        name, start, end = section(index)
        if strings[name:name + 8] == b".rodata\0" and end <= len(data):
            return data[start:end]
    return b""


def system_binary(path, data):
    if path.startswith("usr/share/zoneinfo/") and data.startswith(b"TZif"):
        ZoneInfo.from_file(io.BytesIO(data))
        return True
    if path.startswith(("usr/lib/terminfo/", "usr/share/terminfo/")):
        return len(data) >= 12 and data[:2] in (b"\x1a\x01", b"\x1e\x02")
    if path.startswith("usr/share/tabset/"):
        return data.lstrip(b"\r\n").startswith(b"\x1b")
    if path.startswith("usr/lib/locale/C.utf8/"):
        return len(data) >= 8 and data[2:4] in (b"\x03\x20", b"\x05\x20", b"\x07\x20", b"\x09\x20")
    if path in {"etc/ld.so.cache", "var/cache/ldconfig/aux-cache"}:
        return data.startswith((b"glibc-ld.so.cache", b"glibc-ld.so.auxcache", b"ld.so-1.7.0"))
    if path.endswith("/gconv/gconv-modules.cache"):
        return data.startswith(b"\x24\x03\x01\x20")
    if path.startswith("usr/share/keyrings/") and path.endswith(".gpg"):
        # Debian installs OpenPGP public keyrings in this path.
        return bool(data) and data[0] in (0x98, 0x99, 0x9A, 0xC6)
    if path.endswith(".mo"):
        return len(data) >= 28 and data[:4] in (b"\xde\x12\x04\x95", b"\x95\x04\x12\xde")
    if path.endswith(".gif"):
        return data.startswith((b"GIF87a", b"GIF89a")) and data.endswith(b"\x3b")
    if path == "usr/share/base-files/info.dir":
        return data.startswith(b"-*- Text -*-")
    return False


def foreign_binary(path, data):
    """Recognize and validate foreign node-pty binaries with wide strings."""
    relative = path.removeprefix(NODE_PTY)
    if match := NODE_PTY_WINDOWS.fullmatch(relative):
        if path.endswith(".pdb"):
            if len(data) >= 56 and data.startswith(PDB_MAGIC):
                block, free, count, directory, _, block_map = struct.unpack_from("<6I", data, 32)
                if (block in (512, 1024, 2048, 4096) and block * count == len(data)
                        and free in (1, 2) and 0 < directory <= len(data) and 0 < block_map < count):
                    return True
        elif len(data) >= 64 and data.startswith(b"MZ"):
            offset, = struct.unpack_from("<I", data, 60)
            if 64 <= offset <= len(data) - 26 and data[offset:offset + 4] == b"PE\0\0":
                machine, sections, _, _, _, optional, _ = struct.unpack_from("<HHIIIHH", data, offset + 4)
                if (machine == {"x64": 0x8664, "arm64": 0xAA64}[match[1]]
                        and sections and optional >= 112 and data[offset + 24:offset + 26] == b"\x0b\x02"
                        and offset + 24 + optional + 40 * sections <= len(data)):
                    return True
        raise ValueError("malformed node-pty Windows payload")
    if match := NODE_PTY_DARWIN.fullmatch(relative):
        if len(data) >= 32 and data.startswith(b"\xcf\xfa\xed\xfe"):
            cpu, _, kind, count, commands = struct.unpack_from("<5I", data, 4)
            if (cpu == {"x64": 0x01000007, "arm64": 0x0100000C}[match[1]]
                    and kind == (2 if path.endswith("spawn-helper") else 8)
                    and count and count * 8 <= commands <= len(data) - 32):
                cursor, end = 32, 32 + commands
                for _ in range(count):
                    if cursor + 8 > end:
                        break
                    command, length = struct.unpack_from("<II", data, cursor)
                    if not command or length < 8 or length % 8 or cursor + length > end:
                        break
                    cursor += length
                else:
                    if cursor == end:
                        return True
        raise ValueError("malformed node-pty Mach-O payload")
    return False


def icu_data(path, data):
    if not ICU_DATA.fullmatch(path):
        return False
    if (len(data) < 24 or data[2:4] != b"\xda\x27" or data[8:16] != b"\x00\x00\x02\x00CmnD"
            or not 24 <= int.from_bytes(data[:2], "little") < len(data)):
        raise ValueError("malformed ICU data payload")
    return True


def distro_binary(path, data):
    if path.startswith(NODE_GYP) and "/__pycache__/" in path and path.endswith(".cpython-313.pyc"):
        if (len(data) < 37 or not data.startswith(b"\xf3\x0d\r\n")
                or int.from_bytes(data[4:8], "little") not in (0, 1, 3) or data[16] not in (0x63, 0xE3)):
            raise ValueError("malformed node-gyp bytecode payload")
        return True
    suffix = path[-4:]
    if path.startswith(VIM + "spell/") and suffix in VIM_SPELL:
        if len(data) <= len(VIM_SPELL[suffix]) or not data.startswith(VIM_SPELL[suffix]):
            raise ValueError("malformed Vim spell payload")
        return True
    return False


def apk_tar_projections(data, path, depth, budget, inspect_raw, wide_budget):
    # apk writes physical GNU tar entries. Read one member at a time with
    # strict framing, including padding and the trailer, without extraction.
    source = io.BytesIO(data)
    block = tarfile.BLOCKSIZE
    zero = bytes(block)
    names = set()
    for _ in range(MAX_SCAN_OBJECTS):
        header = source.read(block)
        if header == zero:
            if source.read(block) != zero or len(data) % block or any(source.read()):
                raise ValueError("invalid APK tar terminator")
            return
        if header[257:265] not in (tarfile.GNU_MAGIC, tarfile.POSIX_MAGIC):
            raise ValueError("unsupported APK tar header")
        member = tarfile.TarInfo.frombuf(header, "utf-8", "strict")
        if (member.type not in (tarfile.REGTYPE, tarfile.AREGTYPE) or not 0 <= member.size <= budget[0]
                or member.name in names or any(part in ("", ".", "..") for part in member.name.split("/"))
                or member.linkname or member.sparse is not None):
            raise ValueError("invalid APK tar member")
        names.add(member.name)
        content = source.read(member.size)
        padding = -member.size % block
        if len(content) != member.size or source.read(padding) != bytes(padding):
            raise ValueError("invalid APK tar member framing")
        yield BINARY_BYTES.sub(b"\n", header)
        yield member.name.encode("utf-8")
        if inspect_raw is not None:
            inspect_raw(content)
        yield from text_projections(content, f"{path}/{member.name}", depth + 1, budget, inspect_raw, wide_budget)
    raise ValueError("too many APK tar members")


def wide_projections(data, available):
    for skip, pattern in enumerate(WIDE_ASCII):
        limit = min(MAX_FILE_BYTES, available()) if available is not None else MAX_FILE_BYTES
        with io.BytesIO() as output:
            for match in pattern.finditer(data):
                start, end = match.span()
                limit -= (end - start) // 2 + 1
                if limit < 0:
                    raise ValueError("wide release projection exceeds the scan limit")
                for offset in range(start + skip, end, 64 * 1024):
                    output.write(data[offset:min(offset + 64 * 1024, end):2])
                output.write(b"\n")
            if output.tell():
                yield output.getvalue()


def printable_runs(data):
    """Return BINARY_BYTES.sub(b"\\n", data), built in bounded pieces.

    One substitution over a large executable keeps every printable run alive
    at once: about 4 GB for the 130 MB mise binary, beyond a CI lane's memory.
    Each piece is extended to the end of a binary run, so no run is split and
    the result is byte-identical.
    """
    pieces, start = [], 0
    while start < len(data):
        end = start + BINARY_PIECE_BYTES
        if (run := BINARY_BYTES.match(data, end)) is not None:
            end = run.end()
        pieces.append(BINARY_BYTES.sub(b"\n", data[start:end]))
        start = end
    return b"".join(pieces)


def text_projections(data, path="", depth=0, budget=None, inspect_raw=None, wide_budget=None):
    if budget is None:
        budget = [MAX_FILE_BYTES]
    budget[0] -= len(data)
    if budget[0] < 0 or depth > MAX_EXPANSIONS:
        raise ValueError("release payload exceeds the scan limit")
    if path == APK_SCRIPTS:
        yield from apk_tar_projections(data, path, depth, budget, inspect_raw, wide_budget)
        return
    wide = icu_data(path, data) or (path.startswith(NODE_PTY) and foreign_binary(path, data))
    if wide or distro_binary(path, data):
        yield printable_runs(data)
        if wide:
            yield from wide_projections(data, wide_budget)
        return
    if data.startswith(b"\x7fELF"):
        elf_machine(data)
        yield printable_runs(data)
        return
    if data.startswith(b"\x89PNG\r\n\x1a\n"):
        yield from projections(data)
        return
    if system_binary(path, data):
        yield printable_runs(data)
        return
    codecs = ((b"\x1f\x8b", ".gz", lambda: zlib.decompressobj(16 + zlib.MAX_WBITS)),
              (b"BZh", ".bz2", bz2.BZ2Decompressor), (b"\xfd7zXZ\x00", ".xz", lzma.LZMADecompressor))
    for magic, suffix, decoder in codecs:
        if data.startswith(magic):
            decompressor = decoder()
            expanded = decompressor.decompress(data, budget[0] + 1)
            if not decompressor.eof or decompressor.unused_data:
                raise ValueError("invalid or unsupported compressed payload framing")
            if inspect_raw is not None:
                inspect_raw(expanded)
            yield from text_projections(expanded, path.removesuffix(suffix), depth + 1, budget, inspect_raw, wide_budget)
            return
    if (legacy := project_legacy_text(path, data)) is not None:
        yield legacy
        return
    try:
        data.decode("utf-8")
    except UnicodeError:
        raise ValueError("unsupported binary release payload") from None
    if CONTROL.search(data) and (b"\0" in data or not (path.endswith(TEXT_CODE) or data.startswith((b"#!", b"# ")))):
        raise ValueError("unsupported binary release payload")
    yield CONTROL.sub(b"\n", data)


class PayloadScan:
    def __init__(self, scanner_archive, license_bytes, *, audit_rules, staging_markers=()):
        self.scanner_archive = scanner_archive
        self.license_bytes = license_bytes
        self.audit_rules = audit_rules
        self.staging_markers = tuple(term.encode().lower() for term in staging_markers)
        self.verified = set()
        self.objects = {}
        self.fingerprints = set()
        self.reviewed = reviewed_findings(REVIEWED_FINDINGS)
        self.go_checksums = {}
        self.supervisors = {}
        self.raw_executables = {}
        self.size = 0

    def __enter__(self):
        self.temporary = tempfile.TemporaryDirectory(prefix="public-release-scan-")
        self.directory = Path(self.temporary.name)
        try:
            self.binary = extract_scanner(self.scanner_archive, self.directory)
            self.inputs = self.directory / "objects"
            self.inputs.mkdir()
        except BaseException:
            self.temporary.cleanup()
            raise
        return self

    def __exit__(self, exc_type, exc, traceback):
        self.temporary.cleanup()

    def inspect(self, path, data, *, public_fingerprints=(), extra_text=(), projection=None):
        object_digest = "sha256:" + sha256(data)
        approved_license = path in LICENSE_LOCATIONS and data == self.license_bytes
        key = object_digest, path
        if key in self.verified:
            return object_digest
        if approved_license:
            _, rules = self.audit_rules("LICENSE", data, allow_license=True)
            self.require_rules(rules, object_digest)
        else:
            self.require_markers(data, object_digest, path)
        def inspect_raw(raw):
            self.require_markers(raw, object_digest, path)

        def wide_budget():
            return MAX_SCAN_BYTES - self.size - len(PROJECTION_HEADER)

        variants = ((projection,) if projection is not None else
                    text_projections(data, path, inspect_raw=inspect_raw, wide_budget=wide_budget))
        for text in chain(variants, extra_text):
            if not approved_license:
                self.require_markers(text, object_digest, path)
            self.size += len(PROJECTION_HEADER) + len(text)
            if self.size > MAX_SCAN_BYTES or len(self.objects) >= MAX_SCAN_OBJECTS:
                raise ValueError("release secret scan input exceeds its limit")
            add_input(self.inputs, self.objects, ScanObject(path + "#" + object_digest, object_digest), text)
        identity = path + "#" + object_digest
        if data.startswith(b"\x7fELF") and (identity in self.supervisors or
                                           (b"-----BEGIN" in data and b"PRIVATE KEY" in data)):
            original = self.directory / ("raw-" + object_digest[7:])
            if not original.exists():
                original.write_bytes(data)
            self.raw_executables[identity] = original
        self.fingerprints.update((path + "#" + object_digest, "generic-api-key", sha256(value.encode()))
                                 for value in public_fingerprints)
        self.verified.add(key)
        return object_digest

    def require_markers(self, data, object_digest, path="payload"):
        _, rules = self.audit_rules(path, data, allow_license=False)
        self.require_rules(rules, object_digest)
        if self.staging_markers and any(term in data.lower() for term in self.staging_markers):
            raise MarkerFound(finding("private-staging-reference", object_digest))

    def bind_go_checksums(self, path, binary, approved_sums):
        # Both inputs identify the module and version. The receipt's native
        # buildinfo was captured from the same exact executable digest.
        accepted = {
            row["sum"].encode() for row in binary["dependencies"]
            if GO_MODULE_SUM.fullmatch(row["sum"])
            and (row["path"], row["version"], row["sum"]) in approved_sums
        }
        key = path + "#sha256:" + binary["sha256"]
        self.go_checksums[key] = accepted

    def bind_supervisor(self, native, platform):
        if platform in ELF_MACHINES and native["toolchain"] == "go1.26.11":
            self.supervisors.update({path + "#sha256:" + native["sha256"]: ELF_MACHINES[platform]
                                     for path in SUPERVISOR_PATHS})

    @staticmethod
    def require_rules(rules, object_digest):
        if rules:
            raise MarkerFound(finding(min(rules), object_digest))

    def findings(self, diagnostics=None):
        def verify(item, rule, value, match):
            if not self.verify_match(item, rule, value, match):
                return False
            if diagnostics is not None:
                path = item.path.rsplit("#", 1)[0]
                diagnostics.append({
                    "rule_id": rule, "object_digest": item.digest, "path_sha256": sha256(path.encode()),
                    "value_sha256": sha256(value),
                })
            return True
        for rule, object_digest in secret_findings(self.binary, self.directory, self.inputs, self.objects,
                                                   self.fingerprints, verify_match=verify):
            yield rule, object_digest

    def finish(self):
        for rule, object_digest in self.findings():
            raise MarkerFound(finding(rule, object_digest))

    def verify_match(self, item, rule, value, match):
        path = item.path.rsplit("#", 1)[0]
        key = path, item.digest, rule, sha256(value), sha256(match)
        original = self.raw_executables.get(item.path)
        if key in self.reviewed:
            if rule == "generic-api-key":
                return False
            if original is not None and match == MISE_PEM_DELIMITERS:
                data = original.read_bytes()
                start = data.find(match)
                end = start + len(match)
                if (start >= PEM_CONTEXT_BYTES and end + PEM_CONTEXT_BYTES <= len(data)
                        and data.count(match) == 1
                        and sha256(data[start - PEM_CONTEXT_BYTES:end + PEM_CONTEXT_BYTES]) == self.reviewed[key]):
                    return False
        checksum = value if value.startswith(b"h1:") else b"h1:" + value
        if rule == "generic-api-key" and checksum in match and checksum in self.go_checksums.get(item.path, ()):
            return False
        machine = self.supervisors.get(item.path)
        if (rule == "generic-api-key" and original is not None and machine is not None
                and sha256(match) == SUPERVISOR_RODATA_MATCH):
            data = original.read_bytes()
            if (elf_machine(data) == machine and elf_rodata(data).count(match) == 1
                    and data.count(match) == 1):
                return False
        # PEM is contiguous ASCII. Treat a match synthesized from separate
        # compiled header/suffix strings as a projection artifact.
        return rule != "private-key" or original is None or match in original.read_bytes()
