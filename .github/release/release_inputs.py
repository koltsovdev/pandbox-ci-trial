"""Verify approved notices and anonymous corresponding-source downloads."""

from contextlib import nullcontext
import hashlib
import json
from pathlib import Path
import re
from urllib.request import ProxyHandler, Request, build_opener

from release_build import HTTPSRedirect, MAX_NOTICE_BYTES, PLATFORMS, ROLES
from release_policy import distinct_keys
from release_tag import git


SOURCES_URL = "https://github.com/koltsovdev/pandbox-sources/releases/download"
INPUTS_PATH = ".github/release/inputs"
NAME = re.compile(r"[A-Za-z0-9][A-Za-z0-9._-]{0,138}")
SHA256 = re.compile(r"[a-f0-9]{64}")
MAX_SOURCE_BYTES = 8 * 1024 * 1024 * 1024
MAX_INPUTS_BYTES = 2 * 1024 * 1024


def descriptor(value, limit):
    if (not isinstance(value, dict) or set(value) != {"name", "size", "sha256"}
            or not NAME.fullmatch(value.get("name", "")) or not SHA256.fullmatch(value.get("sha256", ""))
            or type(value.get("size")) is not int or not 0 < value["size"] <= limit):
        raise ValueError("invalid approved release input descriptor")


def approved_inputs(repo, tag):
    raw = git(repo, "show", f"{tag.source}:{INPUTS_PATH}/{tag.version}.json")
    if not raw or len(raw) > MAX_INPUTS_BYTES:
        raise ValueError("release inputs exceeded their proof budget")
    value = json.loads(raw, object_pairs_hook=distinct_keys)
    if (not isinstance(value, dict) or set(value) != {"schema", "version", "platforms"}
            or type(value["schema"]) is not int or value["schema"] != 1 or value["version"] != tag.version
            or set(value["platforms"]) != set(PLATFORMS)):
        raise ValueError("release requires approved inputs for both native platforms")
    for platform in PLATFORMS:
        entry = value["platforms"][platform]
        if (set(entry) != {"notices", "sources", "components"} or set(entry["notices"]) != set(ROLES)
                or not isinstance(entry["sources"], list) or not 0 < len(entry["sources"]) <= 32
                or not isinstance(entry["components"], list) or not entry["components"]):
            raise ValueError("release needs approved notice, source and qualification inputs")
        names = set()
        for item in entry["sources"]:
            descriptor(item, MAX_SOURCE_BYTES)
            if item["name"] in names:
                raise ValueError("duplicate approved corresponding-source asset")
            names.add(item["name"])
        for item in entry["notices"].values():
            descriptor(item, MAX_NOTICE_BYTES)
    return value["platforms"], hashlib.sha256(raw).hexdigest()


def anonymous_asset(tag, item, destination=None):
    opener = build_opener(ProxyHandler({}), HTTPSRedirect())
    request = Request(f"{SOURCES_URL}/{tag.version}/{item['name']}", headers={"Accept-Encoding": "identity"})
    digest = hashlib.sha256()
    remaining = item["size"]
    with opener.open(request, timeout=60) as response, (
        destination.open("xb") if destination is not None else nullcontext(None)
    ) as output:
        while remaining:
            block = response.read(min(1024 * 1024, remaining))
            if not block:
                break
            digest.update(block)
            if output is not None:
                output.write(block)
            remaining -= len(block)
        if remaining or response.read(1) or digest.hexdigest() != item["sha256"]:
            raise ValueError("anonymous release input bytes differ from the approved digest")


def verify_sources(tag, inputs):
    assets = {}
    for entry in inputs.values():
        for item in entry["sources"]:
            prior = assets.setdefault(item["name"], item)
            if prior != item:
                raise ValueError("platforms disagree on corresponding-source bytes")
    for item in assets.values():
        anonymous_asset(tag, item)


def stage_notices(tag, inputs, output):
    output = Path(output)
    output.mkdir(mode=0o700)
    for role in ROLES:
        anonymous_asset(tag, inputs["notices"][role], output / f"{role}.txt")
