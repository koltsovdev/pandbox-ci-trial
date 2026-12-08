"""Materialize exact Git objects as local release build inputs."""

import hashlib
import os
import re
import subprocess


SAFE_PATH = re.compile(r'[a-zA-Z0-9_.-]+(?:/[a-zA-Z0-9_.-]+)*')
SOURCE_URL = "https://github.com/koltsovdev/pandbox"
CONTEXT_READ_CHUNK = 1024 * 1024
BUILD_ROOT_FILES = {".dockerignore", "Dockerfile", "go.mod", "go.sum", "LICENSE"}
BUILD_DIRECTORIES = {
    "cmd", "gelftransport", "images", "internal", "runtime-agent", "web",
}


def git(repo, *args):
    command = ["git", "--no-replace-objects", "-C", str(repo), *args]
    environment = {key: value for key, value in os.environ.items() if not key.startswith("GIT_")}
    environment.update(GIT_CONFIG_NOSYSTEM="1", GIT_CONFIG_GLOBAL=os.devnull, GIT_OPTIONAL_LOCKS="0")
    return subprocess.Popen(command, stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                            stderr=subprocess.DEVNULL, env=environment)


def git_read(repo, *args):
    with git(repo, *args) as process:
        result, _ = process.communicate()
        if process.returncode:
            raise ValueError("could not read approved Git object")
    return result


def valid_path(path):
    return SAFE_PATH.fullmatch(path) and all(part not in ('.', '..', '.git') for part in path.split('/'))


def read_blob(process, oid):
    process.stdin.write(oid + b'\n')
    process.stdin.flush()
    head = process.stdout.readline().split()
    if len(head) != 3 or head[:2] != [oid, b'blob']:
        raise ValueError('unable to read a V1 source blob')
    size = int(head[2])
    blob = process.stdout.read(size)
    if len(blob) != size or process.stdout.read(1) != b'\n':
        raise ValueError('truncated V1 source blob')
    return blob


def source_entries(repo, tree):
    entries = {}
    for row in git_read(repo, "ls-tree", "-rz", tree).split(b"\0")[:-1]:
        fields, name = row.split(b"\t")
        mode, kind, oid = fields.split()
        path = name.decode("ascii")
        if kind != b"blob" or mode not in (b"100644", b"100755") or not valid_path(path):
            raise ValueError("unsupported public release source path or mode")
        entries[path] = (mode, oid)
    return entries


def build_input(path):
    parts = path.split("/")
    if len(parts) == 1:
        return path in BUILD_ROOT_FILES
    if parts[0] not in BUILD_DIRECTORIES:
        return False
    return (not any(part in {"test", "tests", "testdata", "testutil"} for part in parts[1:-1])
            and not parts[-1].endswith("_test.go")
            and not any(term in parts[-1] for term in (".test.", ".spec.")))


def materialize(repo, entries, output, *, production=False):
    """Copy only Git blobs, recording relative name, mode and exact byte digest."""
    output.mkdir(mode=0o700)
    proof = {}
    with git(repo, "cat-file", "--batch") as reader:
        for path, (mode, oid) in sorted(entries.items()):
            if production and not build_input(path):
                continue
            raw = read_blob(reader, oid)
            target = output / path
            target.parent.mkdir(parents=True, exist_ok=True)
            with target.open("xb") as stream:
                stream.write(raw)
            target.chmod(0o555 if mode == b"100755" else 0o444)
            proof[path] = {"mode": mode.decode(), "sha256": hashlib.sha256(raw).hexdigest(), "size": len(raw)}
        reader.stdin.close()
        if reader.wait():
            raise ValueError("public release source read stopped early")
    return proof


def verify_context(root, expected):
    actual = {}
    for path in root.rglob("*"):
        if path.is_symlink() or not (path.is_file() or path.is_dir()):
            raise ValueError("unsafe public build context entry")
        if path.is_file():
            relative = path.relative_to(root).as_posix()
            mode = "100755" if path.stat().st_mode & 0o111 else "100644"
            digest = hashlib.sha256()
            with path.open("rb") as stream:
                for data in iter(lambda: stream.read(CONTEXT_READ_CHUNK), b""):
                    digest.update(data)
            actual[relative] = {"mode": mode, "sha256": digest.hexdigest(), "size": path.stat().st_size}
    if actual != expected:
        raise ValueError("public build context differs from the approved inputs")
