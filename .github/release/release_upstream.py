"""Resolve inherited OCI bytes independently from the release candidate."""

from dataclasses import dataclass
import json
import re
from urllib.parse import urlencode
from urllib.request import Request, build_opener

from release_oci_layout import Descriptor, IMAGE_TYPES, MAX_JSON_BYTES, Registry, document, read_image
from release_payload import sha256
from release_build import HTTPSRedirect


OCI_INDEX = "application/vnd.oci.image.index.v1+json"
DOCKER_INDEX = "application/vnd.docker.distribution.manifest.list.v2+json"
INDEX_TYPES = {OCI_INDEX, DOCKER_INDEX}
MANIFEST_TYPES = set(IMAGE_TYPES) | INDEX_TYPES
MAX_TOKEN_REPLY_BYTES = 128 * 1024
TOKEN_TIMEOUT = 20
MANIFEST_TIMEOUT = 25
BASE_REPOSITORIES = {
    **{name: ("https://registry-1.docker.io", "library/" + name)
       for name in ("alpine", "docker", "golang", "node")},
    "gcr.io/distroless/static-debian12": ("https://gcr.io", "distroless/static-debian12"),
}
PIN = re.compile(r"(?P<repository>[a-z0-9][a-z0-9./_-]*)(?::[a-zA-Z0-9._-]+)?@(?P<digest>sha256:[a-f0-9]{64})")


def docker_token(repo):
    query = urlencode({"service": "registry.docker.io", "scope": f"repository:{repo}:pull"})
    with build_opener(HTTPSRedirect()).open("https://auth.docker.io/token?" + query, timeout=TOKEN_TIMEOUT) as response:
        token = json.loads(response.read(MAX_TOKEN_REPLY_BYTES))["token"]
    if not isinstance(token, str) or not re.fullmatch(r"[A-Za-z0-9_.=-]{1,32768}", token):
        raise ValueError("invalid anonymous registry token")
    return "Bearer " + token


class PublicRegistry(Registry):
    def __init__(self, origin, repo, authorization):
        super().__init__(origin, repo, authorization=authorization)
        self.opener = build_opener(HTTPSRedirect())

    def pinned_manifest(self, digest):
        request = Request(self.repository + "/manifests/" + digest, headers={
            "Accept": ", ".join(sorted(MANIFEST_TYPES)), "Accept-Encoding": "identity",
        })
        if self.authorization:
            request.add_unredirected_header("Authorization", self.authorization)
        with self.opener.open(request, timeout=MANIFEST_TIMEOUT) as response:
            raw = response.read(MAX_JSON_BYTES + 1)
            media_type = response.headers.get_content_type()
            if (response.status != 200 or response.headers.get("Content-Encoding", "identity") != "identity"
                    or media_type not in MANIFEST_TYPES or response.headers.get("Docker-Content-Digest", digest) != digest
                    or not 0 < len(raw) <= MAX_JSON_BYTES or "sha256:" + sha256(raw) != digest):
                raise ValueError("public upstream manifest differs from its approved pin")
        value = document(raw)
        if type(value.get("schemaVersion")) is not int or value["schemaVersion"] != 2 or value.get("mediaType") != media_type:
            raise ValueError("unexpected public upstream manifest envelope")
        return Descriptor(digest, len(raw), media_type), value


def platform_leaf(descriptor, value, platform):
    if descriptor.media_type not in INDEX_TYPES:
        return descriptor
    operating_system, architecture = platform.split("/")
    variants = ("", "v8") if architecture == "arm64" else ("", "v1")
    matches = [
        entry for entry in value["manifests"]
        if entry.get("platform", {}).get("os") == operating_system
        and entry.get("platform", {}).get("architecture") == architecture
        and entry.get("platform", {}).get("variant", "") in variants
    ]
    if len(matches) != 1:
        raise ValueError("approved upstream must resolve one exact native leaf")
    return Descriptor.parse(matches[0], IMAGE_TYPES, MAX_JSON_BYTES, layout=True)


@dataclass(frozen=True)
class UpstreamImage:
    reference: str
    leaf: Descriptor
    layers: tuple

    def json(self):
        return {
            "reference": self.reference, "platform_manifest": self.leaf.json(),
            "layers": [{"descriptor": layer.json(), "diff_id": diff_id} for layer, diff_id in self.layers],
        }


def resolve_upstream(references, platform):
    """Resolve canonical repositories and pins from the approved source recipes."""
    images = []
    for reference in references:
        pin = PIN.fullmatch(reference)
        if pin is None or pin["repository"] not in BASE_REPOSITORIES:
            raise ValueError("release recipe uses an unapproved upstream repository")
        origin, repo = BASE_REPOSITORIES[pin["repository"]]
        token = docker_token(repo) if origin == "https://registry-1.docker.io" else None
        registry = PublicRegistry(origin, repo, token)
        root, value = registry.pinned_manifest(pin["digest"])
        leaf = platform_leaf(root, value, platform)
        image = read_image(registry, leaf, platform)
        images.append(UpstreamImage(reference, leaf, tuple(zip(image.layers, image.diff_ids))))
    return tuple(images)
