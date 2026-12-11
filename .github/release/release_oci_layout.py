"""Read raw OCI leaf objects and verify every layer, including hidden files."""

from contextlib import contextmanager, nullcontext
from dataclasses import dataclass
import gzip
import hashlib
import io
import json
import os
from pathlib import Path
import re
import stat
import struct
import tarfile
import tempfile
from typing import Optional
from urllib.error import HTTPError
from urllib.parse import urlsplit
from urllib.request import HTTPRedirectHandler, ProxyHandler, Request, build_opener
import zlib


OCI_MANIFEST = "application/vnd.oci.image.manifest.v1+json"
OCI_CONFIG = "application/vnd.oci.image.config.v1+json"
OCI_LAYER = "application/vnd.oci.image.layer.v1.tar"
DOCKER_MANIFEST = "application/vnd.docker.distribution.manifest.v2+json"
DOCKER_CONFIG = "application/vnd.docker.container.image.v1+json"
DOCKER_LAYER = "application/vnd.docker.image.rootfs.diff.tar.gzip"
IMAGE_TYPES = {
    OCI_MANIFEST: (OCI_CONFIG, {OCI_LAYER, OCI_LAYER + "+gzip"}),
    DOCKER_MANIFEST: (DOCKER_CONFIG, {DOCKER_LAYER}),
}
DIGEST = re.compile(r"sha256:[a-f0-9]{64}")
REPOSITORY = re.compile(r"[a-z0-9]+(?:[._-][a-z0-9]+)*(?:/[a-z0-9]+(?:[._-][a-z0-9]+)*)*")
MAX_JSON_BYTES = 4 * 1024 * 1024
MAX_LAYER_BYTES = 1024 * 1024 * 1024
MAX_EXPANDED_LAYER_BYTES = 2 * MAX_LAYER_BYTES
MAX_TAR_ENTRIES = 100_000
MAX_FILE_BYTES = 160 * 1024 * 1024
CHUNK = 1024 * 1024
PAYLOAD_PARSE_ERRORS = (tarfile.TarError, EOFError, zlib.error, struct.error, AttributeError)


def sha256(data):
    return hashlib.sha256(data).hexdigest()


def distinct_keys(pairs):
    fields = dict(pairs)
    if len(fields) != len(pairs):
        raise ValueError("duplicate JSON object key")
    return fields


@dataclass(frozen=True)
class Descriptor:
    digest: str
    size: int
    media_type: str

    @classmethod
    def parse(cls, value, media, size_limit, *, layout=False):
        fields = {"digest", "size", "mediaType", "annotations"}
        if layout:
            fields.add("platform")
        if (not isinstance(value, dict)
                or set(value) - fields
                or not isinstance(value.get("digest"), str) or not DIGEST.fullmatch(value["digest"])
                or not isinstance(value.get("mediaType"), str) or value["mediaType"] not in media
                or type(value.get("size")) is not int or not 0 < value["size"] <= size_limit):
            raise ValueError("unsupported OCI object descriptor")
        return cls(value["digest"], value["size"], value["mediaType"])

    def json(self):
        return {"digest": self.digest, "size": self.size, "mediaType": self.media_type}

    @property
    def object_key(self):
        return "blobs/sha256/" + self.digest[7:]


@dataclass(frozen=True)
class Layout:
    root: Path

    def leaf(self):
        index = document((self.root / "index.json").read_bytes())
        leaves = index.get("manifests")
        if index.get("schemaVersion") != 2 or not isinstance(leaves, list) or len(leaves) != 1:
            raise ValueError("OCI build output must contain exactly one leaf")
        return Descriptor.parse(leaves[0], IMAGE_TYPES, MAX_JSON_BYTES, layout=True)

    def open(self, descriptor, *, manifest=False):
        return self._open_key(descriptor.object_key)

    @contextmanager
    def _open_key(self, object_key):
        path = self.root / object_key
        if any(parent.is_symlink() for parent in (self.root, path.parent, path.parent.parent)):
            raise ValueError("OCI layout object path is not owned by the staging layout")
        with os.fdopen(os.open(path, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK), "rb") as stream:
            if not stat.S_ISREG(os.fstat(stream.fileno()).st_mode):
                raise ValueError("OCI layout object must be a regular file")
            yield stream


class RejectRedirect(HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        raise ValueError("OCI object transport redirected")


class Registry:
    """Digest-only GETs from the configured private transport."""

    def __init__(self, origin, repository, *, authorization=None, loopback=False, cache_scope=None):
        parsed = urlsplit(origin)
        insecure_fixture = loopback and parsed.scheme == "http" and parsed.hostname in ("127.0.0.1", "::1")
        if ((parsed.scheme != "https" and not insecure_fixture) or not parsed.hostname
                or parsed.username is not None or parsed.password is not None
                or parsed.path not in ("", "/") or parsed.query or parsed.fragment
                or not REPOSITORY.fullmatch(repository)):
            raise ValueError("invalid private OCI transport")
        self.repository = origin.rstrip("/") + "/v2/" + repository
        self.authorization = authorization
        self.cache_scope = cache_scope if loopback else None
        self.opener = build_opener(RejectRedirect(), ProxyHandler({})) if loopback else build_opener(RejectRedirect())

    @contextmanager
    def open(self, descriptor, *, manifest=False):
        kind = "manifests" if manifest else "blobs"
        headers = {"Accept": descriptor.media_type, "Accept-Encoding": "identity"}
        request = Request(f"{self.repository}/{kind}/{descriptor.digest}", headers=headers)
        if self.authorization:
            request.add_unredirected_header("Authorization", self.authorization)
        try:
            response = self.opener.open(request, timeout=30)
        except HTTPError as error:
            error.close()
            raise ValueError("OCI transport could not read a pinned object") from None
        with response:
            accepted = {descriptor.media_type}
            if not manifest:
                accepted.add("application/octet-stream")
            if (response.status != 200 or response.headers.get_content_type() not in accepted
                    or response.headers.get("Content-Encoding", "identity").lower() != "identity"
                    or response.headers.get("Docker-Content-Digest", descriptor.digest) != descriptor.digest):
                raise ValueError("OCI transport response does not match its descriptor")
            yield response


def document(data):
    if not 0 < len(data) <= MAX_JSON_BYTES:
        raise ValueError("OCI JSON size is out of range")
    def reject_constant(_):
        raise ValueError("OCI JSON contains a nonstandard constant")
    value = json.loads(data, object_pairs_hook=distinct_keys, parse_constant=reject_constant)
    if not isinstance(value, dict):
        raise ValueError("OCI JSON object required")
    return value


def copy_verified(store, descriptor, target=None, *, manifest=False):
    digest = hashlib.sha256()
    remaining = descriptor.size
    with store.open(descriptor, manifest=manifest) as source:
        while remaining:
            data = source.read(min(remaining, CHUNK))
            if not data:
                raise ValueError("OCI object was truncated")
            if target is not None:
                target.write(data)
            digest.update(data)
            remaining -= len(data)
        if source.read(1) or "sha256:" + digest.hexdigest() != descriptor.digest:
            raise ValueError("OCI object size or digest differs")
    if target is not None:
        target.seek(0)


def read_object(store, descriptor, *, manifest=False):
    raw = io.BytesIO()
    copy_verified(store, descriptor, raw, manifest=manifest)
    return raw.getvalue()


def expanded_layer(source, media, target, diff_id):
    digest, size = hashlib.sha256(), 0
    with (nullcontext(source) if media == OCI_LAYER else gzip.GzipFile(fileobj=source, mode="rb")) as stream:
        for data in iter(lambda: stream.read(CHUNK), b""):
            size += len(data)
            if size > MAX_EXPANDED_LAYER_BYTES:
                raise ValueError("OCI expanded layer exceeds the proof limit")
            if target is not None:
                target.write(data)
            digest.update(data)
    if "sha256:" + digest.hexdigest() != diff_id:
        raise ValueError("OCI layer diffID differs")
    if target is not None:
        target.seek(0)


def read_exact(source, size):
    data = source.read(size)
    if len(data) != size:
        raise ValueError("OCI tar member was truncated")
    return data


def pax_fields(data):
    result = {}
    while data:
        length, sep, _ = data.partition(b" ")
        if not sep or not length.isdigit() or len(length) > 8:
            raise ValueError("invalid OCI PAX record length")
        count = int(length)
        if not len(length) + 3 <= count <= len(data) or data[count - 1:count] != b"\n":
            raise ValueError("invalid OCI PAX record")
        key, equals, value = data[len(length) + 1:count - 1].partition(b"=")
        if not key or not equals or key in result or key.startswith(b"GNU.sparse") or key == b"size":
            raise ValueError("unsupported OCI PAX record")
        result[key] = value
        data = data[count:]
    return result


def entry_name(name):
    while name.startswith("./"):
        name = name[2:]
    name = name.rstrip("/")
    if name in ("", "."):
        return ""
    if name.startswith("/") or any(part in ("", ".", "..") for part in name.split("/")) or "\0" in name:
        raise ValueError("unsafe OCI layer path")
    return name


@dataclass(frozen=True)
class LayerFile:
    digest: str
    mode: int
    size: int
    data: Optional[bytes] = None


def read_layer(source, collect):
    """Read physical tar headers so PAX and whiteouts cannot hide bytes."""
    files = {}
    overrides = {}
    zero = bytes(tarfile.BLOCKSIZE)
    for _ in range(MAX_TAR_ENTRIES):
        header = read_exact(source, tarfile.BLOCKSIZE)
        if header == zero:
            if read_exact(source, tarfile.BLOCKSIZE) != zero or overrides:
                raise ValueError("invalid OCI tar terminator")
            for tail in iter(lambda: source.read(CHUNK), b""):
                if any(tail) or len(tail) % tarfile.BLOCKSIZE:
                    raise ValueError("unexpected bytes after OCI tar terminator")
            return files
        member = tarfile.TarInfo.frombuf(header, "utf-8", "strict")
        if not 0 <= member.size <= MAX_FILE_BYTES:
            raise ValueError("OCI tar entry exceeds the proof limit")
        if member.type in (tarfile.XHDTYPE, tarfile.GNUTYPE_LONGNAME, tarfile.GNUTYPE_LONGLINK) and member.size > CHUNK:
            raise ValueError("OCI tar metadata exceeds the proof limit")
        data = read_exact(source, member.size)
        if any(read_exact(source, -member.size % tarfile.BLOCKSIZE)):
            raise ValueError("invalid OCI tar padding")
        if member.type in (tarfile.XHDTYPE, tarfile.GNUTYPE_LONGNAME, tarfile.GNUTYPE_LONGLINK):
            fields = (pax_fields(data) if member.type == tarfile.XHDTYPE else
                      {b"path" if member.type == tarfile.GNUTYPE_LONGNAME else b"linkpath": data.rstrip(b"\0")})
            if fields.keys() & overrides.keys():
                raise ValueError("duplicate OCI tar extension field")
            overrides.update(fields)
            continue
        name = entry_name(overrides.get(b"path", member.name.encode()).decode("utf-8"))
        overrides.clear()
        if name in files:
            raise ValueError("duplicate OCI layer path")
        if member.type in (tarfile.REGTYPE, tarfile.AREGTYPE):
            files[name] = LayerFile("sha256:" + sha256(data), member.mode, member.size, data if collect(name) else None)
        elif member.type in (tarfile.DIRTYPE, tarfile.SYMTYPE, tarfile.LNKTYPE,
                             tarfile.CHRTYPE, tarfile.BLKTYPE, tarfile.FIFOTYPE) and not data:
            files[name] = member.type
        else:
            raise ValueError("unsupported OCI tar entry type")
    raise ValueError("too many physical OCI tar entries")


@dataclass(frozen=True)
class Image:
    manifest: Descriptor
    config: Descriptor
    layers: tuple[Descriptor, ...]
    diff_ids: tuple[str, ...]
    configuration: dict
    files: dict

    def closure(self):
        return {"manifest": self.manifest.json(), "config": self.config.json(),
                "layers": [layer.json() for layer in self.layers]}


def apply_layer(files, additions):
    # Whiteouts apply to the lower filesystem, including when the same layer
    # also adds a file at that name.
    removed = set()
    replaced = set()
    opaque = set()
    for name in additions:
        parent, _, base = name.rpartition("/")
        if base == ".wh..wh..opq":
            opaque.add(parent)
        elif base.startswith(".wh."):
            removed.add((parent + "/" if parent else "") + base[4:])
        elif additions[name] != tarfile.DIRTYPE:
            replaced.add(name)
    for name in list(files):
        if name in removed or "" in opaque:
            del files[name]
            continue
        parent = name.rpartition("/")[0]
        while parent:
            if parent in removed or parent in opaque or parent in replaced:
                del files[name]
                break
            parent = parent.rpartition("/")[0]
    files.update((name, item) for name, item in additions.items()
                 if not name.rsplit("/", 1)[-1].startswith(".wh."))


def read_image(store, leaf, platform):
    raw_manifest = read_object(store, leaf, manifest=True)
    manifest = document(raw_manifest)
    if (set(manifest) - {"schemaVersion", "mediaType", "config", "layers", "annotations"}
            or type(manifest.get("schemaVersion")) is not int or manifest["schemaVersion"] != 2
            or manifest.get("mediaType") != leaf.media_type
            or not isinstance(manifest.get("layers"), list)):
        raise ValueError("expected a runnable OCI leaf without foreign descriptors")
    config_type, layer_types = IMAGE_TYPES[leaf.media_type]
    config = Descriptor.parse(manifest["config"], {config_type}, MAX_JSON_BYTES)
    layers = tuple(Descriptor.parse(row, layer_types, MAX_LAYER_BYTES) for row in manifest["layers"])
    if not layers or len(layers) > 128:
        raise ValueError("invalid OCI layer count")
    raw_config = read_object(store, config)
    configuration = document(raw_config)
    if f'{configuration.get("os")}/{configuration.get("architecture")}' != platform:
        raise ValueError("OCI config platform differs")
    rootfs = configuration["rootfs"]
    diff_ids = rootfs["diff_ids"]
    if (rootfs.get("type") != "layers" or not isinstance(diff_ids, list) or len(layers) != len(diff_ids)
            or any(not isinstance(diff_id, str) or not DIGEST.fullmatch(diff_id) for diff_id in diff_ids)):
        raise ValueError("OCI root filesystem differs from the layer graph")
    return Image(leaf, config, layers, tuple(diff_ids), configuration, {})


def verify_layer(store, layer, diff_id, expanded):
    with tempfile.TemporaryFile() as compressed:
        copy_verified(store, layer, compressed)
        expanded_layer(compressed, layer.media_type, expanded, diff_id)


def verify_image(store, leaf, platform, collect, checked_layers, *, upstream_layers=frozenset()):
    image = read_image(store, leaf, platform)
    for layer, diff_id in zip(image.layers, image.diff_ids):
        scope = getattr(store, "cache_scope", None) or store
        raw_key = scope, layer, diff_id
        contents_key = layer, diff_id
        inherited = contents_key in upstream_layers
        if inherited or contents_key in checked_layers:
            if raw_key not in checked_layers:
                verify_layer(store, layer, diff_id, None)
        else:
            with tempfile.TemporaryFile() as expanded:
                verify_layer(store, layer, diff_id, expanded)
                checked_layers[contents_key] = read_layer(expanded, collect)
        checked_layers[raw_key] = True
        if not inherited:
            apply_layer(image.files, checked_layers[contents_key])
    return image
