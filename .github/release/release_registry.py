"""Promote and verify native OCI manifests without digest conversion."""

from base64 import b64encode
from contextlib import contextmanager
from http.client import HTTPException
import json
import re
import shutil
import subprocess
from urllib.error import HTTPError
from urllib.parse import urlencode, urljoin, urlsplit
from urllib.request import ProxyHandler, Request, build_opener

from release_ci import NoRedirect
from release_build import PLATFORMS, REPOSITORIES, ROLES, json_bytes, write_new
from release_oci_layout import Descriptor, IMAGE_TYPES, Layout, MAX_JSON_BYTES, copy_verified, read_image
from release_receipts import read_native
from release_inputs import approved_inputs, verify_sources
from release_payload import PAYLOAD_PARSE_ERRORS
import public_release as release


REGISTRY = 'https://ghcr.io'
INDEX = "application/vnd.oci.image.index.v1+json"
UPLOAD_PATH = re.compile(r"(?:uploads/[A-Za-z0-9_-]{1,128}|upload/[0-9]{1,16}\.[A-Za-z0-9_-]{1,111})")
# release-promoted-1, run 47229267829/1, artifact 15786748297.
OLD_V011_TAG = "2e962927ef9075cf463aa783784e923c4cfdec88"
OLD_V011_INDEXES = {
    "manager": "sha256:292803823534d75723e58b9f191aad2ce8ac83b7c8d27654e2924db4a3a39653",
    "tool_worker": "sha256:373d7270c4682535da78aa3463fe85e7e1b616dd4c1adf6f4fb9148166022c3a",
    "sandbox_base": "sha256:f62d3177178a1df83aa91cd862db1cf4ebc008bebbfdb400914f9d5bf0fad53a",
    "sandbox_prerequisites": "sha256:6a6d8a6e3b6b3a1d1fef3fe6f8e494f4c3d702f3bffddb82efcd8feb3b578e7e",
}


class PackageWriteRefused(ValueError):
    def __init__(self, repository):
        super().__init__(f"GHCR refused Actions writes to {repository}. Check Manage Actions access for this repository.")


class PromotionError(ValueError):
    def __init__(self, code):
        super().__init__(code)
        self.code = code


@contextmanager
def promotion_phase(code, *, repository=None):
    try:
        yield
    except HTTPError as error:
        with error:
            if repository is not None and error.code in (401, 403, 404):
                raise PackageWriteRefused(repository) from None
            raise PromotionError(code) from None
    except (PackageWriteRefused, PromotionError):
        raise
    except (OSError, HTTPException, ValueError, TypeError, KeyError, subprocess.SubprocessError, *PAYLOAD_PARSE_ERRORS):
        raise PromotionError(code) from None


def cancel_unsupported(error):
    body = error.read(4097)
    if len(body) > 4096:
        return False
    value = release.decode_json(body, "GHCR cancellation")
    errors = value.get("errors") if isinstance(value, dict) else None
    return (isinstance(errors, list) and len(errors) == 1
            and isinstance(errors[0], dict) and errors[0].get("code") == "UNSUPPORTED")


class Registry:
    def __init__(self, token, scratch, lock_fd=None):
        self.opener = build_opener(ProxyHandler({}), NoRedirect())
        self.credential = b64encode(('koltsovdev:' + token).encode('ascii')).decode('ascii')
        self.authfile = scratch / 'ghcr-auth.json'
        self.scratch = scratch
        self.lock_fd = lock_fd
        self.skopeo = shutil.which('skopeo')

    def access_token(self, namespace, *, anonymous=False):
        scope = f'repository:{namespace}:' + ('pull' if anonymous else 'pull,push')
        query = urlencode({'service': 'ghcr.io', 'scope': scope})
        credentials = {} if anonymous else {'Authorization': 'Basic ' + self.credential}
        with self.opener.open(Request(REGISTRY + '/token?' + query, headers=credentials), timeout=30) as response:
            body = response.read(64 * 1024 + 1)
        if len(body) > 64 * 1024:
            raise ValueError('GHCR token response exceeds its limit')
        return release.decode_json(body, 'GHCR token')['token']

    def read_manifest(self, repository, ref, media_type, limit, *, anonymous=False):
        namespace = repository.removeprefix("ghcr.io/")
        token = self.access_token(namespace, anonymous=anonymous)
        url = f"{REGISTRY}/v2/{namespace}/manifests/{ref}"
        request = Request(url, headers={"Authorization": "Bearer " + token, "Accept": media_type})
        try:
            with self.opener.open(request, timeout=30) as response:
                data = response.read(limit + 1)
                if not 0 < len(data) <= limit or response.headers.get_content_type() != media_type:
                    raise ValueError("GHCR manifest response differs from the required media type or size")
        except HTTPError as exc:
            if exc.code == 404:
                exc.close()
                return None
            raise
        return data

    def exact_manifest(self, reference, expected, *, anonymous=False, alias=None):
        repository, digest = reference.split("@")
        data = self.read_manifest(repository, alias or digest, expected["mediaType"], expected["size"],
                                  anonymous=anonymous)
        if data is None:
            return False
        if len(data) != expected["size"] or "sha256:" + release.sha256(data) != digest:
            raise ValueError('GHCR leaf manifest read-back differs from the verified bytes')
        return True

    def require_write(self, repository, check_before_write):
        # Starting an empty upload proves more than a token or manifest GET.
        namespace = repository.removeprefix("ghcr.io/")
        path = f"/v2/{namespace}/blobs/"
        url = REGISTRY + path + "uploads/"
        with promotion_phase("probe_token", repository=repository):
            headers = {"Authorization": "Bearer " + self.access_token(namespace)}
        with promotion_phase("live_tag"):
            check_before_write()
        with promotion_phase("probe_post", repository=repository):
            with self.opener.open(Request(url, data=b"", headers=headers, method="POST"), timeout=30) as reply:
                if reply.status != 202:
                    raise ValueError("GHCR did not start the empty upload")
                uploaded_to = reply.headers.get("Location", "")
        with promotion_phase("probe_location"):
            location = urljoin(url, uploaded_to)
            target = urlsplit(location)
            upload = target.path.removeprefix(path)
            if (target.scheme != "https" or target.netloc != "ghcr.io"
                    or not target.path.startswith(path) or re.search(r"[\x00-\x20\x7f#]", uploaded_to)
                    or any(segment in (".", "..") for segment in urlsplit(uploaded_to).path.split("/"))
                    or not UPLOAD_PATH.fullmatch(upload)):
                raise ValueError("GHCR returned an invalid empty upload location")
        with promotion_phase("live_tag"):
            check_before_write()
        with promotion_phase("probe_cancel", repository=repository):
            try:
                request = Request(location, headers=headers | {"Content-Length": "0"}, method="DELETE")
                with self.opener.open(request, timeout=30) as reply:
                    if reply.status != 204:
                        raise ValueError("GHCR did not confirm cancellation of the empty upload")
            except HTTPError as error:
                if error.code != 405:
                    raise
                with error:
                    # GHCR leaves an unused upload to expire when cancellation is unsupported.
                    if not cancel_unsupported(error):
                        raise ValueError("GHCR did not confirm cancellation of the empty upload") from None

    def put_index(self, repository, ref, data, expected):
        namespace = repository.removeprefix("ghcr.io/")
        token = self.access_token(namespace)
        request = Request(f"{REGISTRY}/v2/{namespace}/manifests/{ref}", data=data, method="PUT", headers={
            "Authorization": "Bearer " + token, "Content-Type": INDEX,
        })
        try:
            with self.opener.open(request, timeout=60) as response:
                if response.status != 201 or response.headers.get("Docker-Content-Digest") != expected["digest"]:
                    raise ValueError("GHCR index publication did not match the approved bytes")
        except HTTPError as error:
            if error.code < 500:
                raise
            error.close()
            # A server error may arrive after PUT committed. Only read back.
        except (OSError, HTTPException):
            # The response may have been lost after PUT committed.
            pass
        reference = repository + "@" + expected["digest"]
        if not self.exact_manifest(reference, expected, anonymous=True, alias=ref):
            raise ValueError("the release index is not anonymously available")

    def alias_digest(self, repository, version, *, anonymous=False):
        data = self.read_manifest(repository, version, INDEX, MAX_JSON_BYTES, anonymous=anonymous)
        return None if data is None else "sha256:" + release.sha256(data)

    def copy(self, layout, selector, reference):
        if not self.skopeo:
            raise ValueError('OCI promotion requires skopeo')
        if not self.authfile.exists():
            self.authfile.touch(mode=0o600, exist_ok=False)
            self.authfile.write_text(json.dumps({'auths': {'ghcr.io': {'auth': self.credential}}}))
            (self.scratch / 'registries.conf').write_text('')
            (self.scratch / 'registries.d').mkdir(mode=0o700)
            (self.scratch / 'policy.json').write_text(json.dumps({
                'default': [{'type': 'reject'}],
                'transports': {'oci': {'': [{'type': 'insecureAcceptAnything'}]}},
            }))
        result = subprocess.run(
            [self.skopeo, '--registries-conf', str(self.scratch / 'registries.conf'),
             '--registries.d', str(self.scratch / 'registries.d'), '--policy', str(self.scratch / 'policy.json'),
             'copy', '--preserve-digests', '--dest-authfile', str(self.authfile),
             '--dest-tls-verify=true', f'oci:{layout}:{selector}', 'docker://' + reference],
            env={'PATH': '/usr/bin:/bin', 'LC_ALL': 'C', 'XDG_CONFIG_HOME': str(self.scratch)},
            pass_fds=() if self.lock_fd is None else (self.lock_fd,),
            stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, check=False, timeout=900,
        )
        if result.returncode:
            raise ValueError('digest-preserving GHCR promotion did not complete')


def assemble_oci(native_root, tag, signed, target, artifacts):
    target.mkdir(mode=0o700)
    (target / "blobs/sha256").mkdir(parents=True)
    manifests, objects, entries = {}, set(), []
    for platform in PLATFORMS:
        directory, native, metadata = read_native(native_root, tag, platform, artifacts[platform])
        if metadata != signed.receipt["native"][platform] or native["inputs_sha256"] != signed.receipt["inputs_sha256"]:
            raise ValueError("native staged bytes differ from the signed release admission")
        store = Layout(directory / "staging")
        manifests[platform] = {}
        for role in ROLES:
            leaf = Descriptor.parse(native["oci"][role]["manifest"], IMAGE_TYPES, MAX_JSON_BYTES)
            image = read_image(store, leaf, platform)
            for item in (image.manifest, image.config, *image.layers):
                if item not in objects:
                    with (target / item.object_key).open("xb") as output:
                        copy_verified(store, item, output, manifest=item == leaf)
                    objects.add(item)
            selector = platform.replace("/", "-") + "-" + role
            manifests[platform][role] = selector, leaf.json()
            entries.append(leaf.json() | {"annotations": {"org.opencontainers.image.ref.name": selector}})
    write_new(target / "oci-layout", b'{"imageLayoutVersion":"1.0.0"}\n')
    write_new(target / "index.json", json_bytes({"schemaVersion": 2, "manifests": entries}))
    return manifests


def index_manifest(manifests, role):
    data = json_bytes({
        "schemaVersion": 2, "mediaType": INDEX,
        "manifests": [
            manifests[platform][role] | {"platform": {"os": "linux", "architecture": platform.split("/")[1]}}
            for platform in PLATFORMS
        ],
    })
    return data, {"digest": "sha256:" + release.sha256(data), "size": len(data), "mediaType": INDEX}


def old_index_digests(tag):
    if (tag.repository == "koltsovdev/pandbox" and tag.repository_id == 1478543302
            and tag.version == "v0.1.1" and tag.tag_object != OLD_V011_TAG):
        return OLD_V011_INDEXES
    return {}


def alias_state(registry, repositories, version, indexes, permitted, *, anonymous=False):
    observed = {}
    with promotion_phase("index_alias_admission"):
        for role, repository in repositories.items():
            digest = registry.alias_digest(repository, version, anonymous=anonymous)
            if digest not in (None, indexes[role]["digest"], permitted.get(role)):
                raise ValueError("release index alias has an unknown digest")
            observed[role] = digest
    return observed


def finalize_indexes(registry, repositories, version, manifests, indexes, permitted, check_draft):
    payloads = {}
    for role in repositories:
        data, expected = index_manifest(manifests, role)
        if expected != indexes[role]:
            raise PromotionError("index_binding")
        payloads[role] = data
    # Reject unknown state across all aliases before changing any one of them.
    observed = alias_state(registry, repositories, version, indexes, permitted)
    for role, repository in repositories.items():
        expected = indexes[role]
        if observed[role] != expected["digest"]:
            check_draft()
            with promotion_phase("index_alias_put"):
                if registry.alias_digest(repository, version) != observed[role]:
                    raise ValueError("release index alias changed before publication")
                registry.put_index(repository, version, payloads[role], expected)
    with promotion_phase("index_alias_readback"):
        for role, repository in repositories.items():
            expected = indexes[role]
            if not registry.exact_manifest(repository + "@" + expected["digest"], expected,
                                           anonymous=True, alias=version):
                raise ValueError("release index alias was not published")


def promote_release(repo, tag, signed, native_root, scratch, token, artifacts):
    with promotion_phase("source_verify"):
        inputs, input_digest = approved_inputs(repo, tag)
        if input_digest != signed.receipt["inputs_sha256"]:
            raise ValueError("release input approval changed before promotion")
        verify_sources(tag, inputs)
    scratch.mkdir(mode=0o700)
    registry = Registry(token, scratch)

    def live():
        with promotion_phase("live_tag"):
            tag.verify_live(repo)

    for repository in REPOSITORIES.values():
        registry.require_write(repository, live)
    layout = scratch / "layout"
    with promotion_phase("oci_assemble"):
        manifests = assemble_oci(native_root, tag, signed, layout, artifacts)
    for platform in PLATFORMS:
        for role, (selector, leaf) in manifests[platform].items():
            reference = REPOSITORIES[role] + "@" + leaf["digest"]
            with promotion_phase("leaf_readback"):
                present = registry.exact_manifest(reference, leaf)
            if not present:
                live()
                with promotion_phase("leaf_copy"):
                    registry.copy(layout, selector, reference)
            with promotion_phase("leaf_readback"):
                if not registry.exact_manifest(reference, leaf, anonymous=True):
                    raise ValueError("an exact native release leaf is not anonymously available")
    leaves = {
        platform: {role: data[1] for role, data in selected.items()}
        for platform, selected in manifests.items()
    }
    indexes = {}
    for role, repository in REPOSITORIES.items():
        data, expected = index_manifest(leaves, role)
        digest = expected["digest"]
        with promotion_phase("index_stage"):
            if not registry.exact_manifest(repository + "@" + digest, expected, anonymous=True):
                live()
                registry.put_index(repository, digest, data, expected)
        indexes[role] = expected
    return {"manifests": leaves, "indexes": indexes}


def verify_promoted(tag, signed, proof):
    if proof.get("anonymous_ghcr") is not True or set(proof.get("manifests", {})) != set(PLATFORMS):
        raise ValueError("release promotion has no anonymous readback proof")
    manifests, indexes = proof["manifests"], proof["indexes"]
    if set(indexes) != set(ROLES):
        raise ValueError("release promotion did not cover the expected indexes")
    registry = Registry("", signed.root)
    manifest, signatures = signed.read(release.MANIFEST_NAME), signed.read(release.SIGNATURES_NAME)
    from release_crypto import approved_anchor
    for platform in PLATFORMS:
        selected = release.verify_manifest(manifest, signatures, [approved_anchor()], tag.version, platform)
        if set(manifests[platform]) != set(selected.images):
            raise ValueError("release promotion omitted a signed image")
        for role, reference in selected.images.items():
            leaf = manifests[platform][role]
            leaf_descriptor = Descriptor.parse(leaf, IMAGE_TYPES, MAX_JSON_BYTES)
            if reference != REPOSITORIES[role] + "@" + leaf_descriptor.digest or not registry.exact_manifest(
                reference, leaf, anonymous=True,
            ):
                raise ValueError("promoted release no longer matches the signed images")
    for role, repository in REPOSITORIES.items():
        index = Descriptor.parse(indexes[role], {INDEX}, MAX_JSON_BYTES)
        if index.json() != index_manifest(manifests, role)[1]:
            raise ValueError("promoted release index does not bind the signed leaves")
        if not registry.exact_manifest(repository + "@" + index.digest, index.json(), anonymous=True):
            raise ValueError("promoted release index is no longer available")
