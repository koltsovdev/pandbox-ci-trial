"""Verify exact OCI and installer payload bytes for publication."""

from release_oci_layout import Descriptor, IMAGE_TYPES, LayerFile, Layout, MAX_JSON_BYTES, copy_verified, document, verify_image, read_image
from release_payload import ELF_MACHINES, SUPERVISOR_PATHS, elf_machine, sha256
from release_build import (
    LICENSE_NAME, NOTICE_NAME, NOTICE_ROOT, PREREQUISITE_LABEL, REPOSITORIES, REVISION_LABEL, ROLES, SOURCE_LABEL,
    VERSION_LABEL, bounded_file, check_binary_receipt, json_bytes, release_refs,
)
from release_context import SOURCE_URL


# public_release_build binds these product helpers to the trusted checkout.
import public_bundle
import public_release


BINARIES = {"manager": "app/pandbox", "tool_worker": "usr/local/bin/pandbox-tool-worker"}
ARCHIVE_NOTICE = "deploy/third-party-notices.txt"
IMAGE_NOTICE = f"{NOTICE_ROOT}/{NOTICE_NAME}"
IMAGE_LICENSE = f"{NOTICE_ROOT}/{LICENSE_NAME}"
RUNTIME_CONTRACTS = {
    "io.pandbox.runtime.protocol": "pandbox.runtime.v1",
    "io.pandbox.runtime.contract": "internal/runtime/current-contract.json",
    "io.pandbox.runtime.auth-owner-contract": "internal/runtime/auth-owner-contract.json",
}
PACKAGE_METADATA = ("lib/apk/db/installed", "var/lib/dpkg/status", "etc/os-release", "usr/lib/os-release")
QUALIFICATION_CATEGORIES = {"base-image", "system-package", "runtime-dependency"}


def file_descriptor(name, data):
    return {"name": name, "size": len(data), "sha256": sha256(data)}


def pinned_document(path, expected_sha, limit=MAX_JSON_BYTES):
    raw = bounded_file(path, limit)
    if sha256(raw) != expected_sha:
        raise ValueError("release metadata does not match its independently pinned digest")
    return document(raw)


def expected_build(build, cut, platform, context_sha, upstream=None):
    if (build.get("schema") != 1 or build.get("source") != cut.root or build.get("tree") != cut.tree
            or build.get("platform") != platform or build.get("version") != cut.version
            or build.get("build_context_sha256") != context_sha or build.get("outputs", {}).keys() != REPOSITORIES.keys()):
        raise ValueError("foreign public release build receipt")
    if upstream is not None and build.get("inputs") != upstream:
        raise ValueError("native build upstream pins differ from the approved recipes")
    check_binary_receipt(build.get("binaries"), platform, cut)
    return {role: Descriptor.parse(value, IMAGE_TYPES, MAX_JSON_BYTES) for role, value in build["outputs"].items()}


def stage_objects(build_dir, output, descriptors, platform):
    """Copy only the four leaves' exact immutable closure into private staging."""
    output.mkdir(mode=0o700)
    (output / "blobs/sha256").mkdir(parents=True)
    seen = set()
    for role, leaf in descriptors.items():
        layout = Layout(build_dir / "layouts" / role)
        if layout.leaf() != leaf:
            raise ValueError("build layout leaf differs from its receipt")
        image = read_image(layout, leaf, platform)
        for desc in (leaf, image.config, *image.layers):
            if desc in seen:
                continue
            with (output / desc.object_key).open("xb") as destination:
                copy_verified(layout, desc, destination, manifest=desc == leaf)
            seen.add(desc)


def collect_data(path):
    return path in BINARIES.values() or path in SUPERVISOR_PATHS or path in {IMAGE_LICENSE, IMAGE_NOTICE} or package_metadata(path)


def package_metadata(path):
    node_paths = ("opt/pandbox/runtime/node_modules/", "usr/local/lib/node_modules/", "usr/lib/node_modules/")
    return (path in PACKAGE_METADATA or path.startswith("var/lib/dpkg/status.d/")
            or (path.startswith(node_paths) and path.endswith("/package.json")))


def file_at(image, path):
    item = image.files.get(path)
    if not isinstance(item, LayerFile) or item.data is None:
        raise ValueError("release image is missing a required regular file")
    return item


def go_dependencies(binary, platform, proof):
    if (not binary.mode & 0o111 or elf_machine(binary.data) != ELF_MACHINES[platform]
            or binary.digest != "sha256:" + proof["sha256"]):
        raise ValueError("release binary differs from the native identity evidence")
    return proof["dependencies"]


def recipe_contract(source):
    """Read the contract labels used by the approved runtime recipe."""
    recipe = (source / "images/sandbox-base/Dockerfile").read_text()
    result = {}
    for key in RUNTIME_CONTRACTS:
        matches = [part.split('"', 1)[0] for part in recipe.split(f'{key}="')[1:]]
        if len(matches) != 1:
            raise ValueError("public runtime recipe must declare a single contract label")
        result[key] = matches[0]
    if (result["io.pandbox.runtime.protocol"] != RUNTIME_CONTRACTS["io.pandbox.runtime.protocol"]
            or result["io.pandbox.runtime.contract"] != sha256((source / RUNTIME_CONTRACTS["io.pandbox.runtime.contract"]).read_bytes())
            or result["io.pandbox.runtime.auth-owner-contract"] != sha256(
                (source / "internal/runtime/process-contract.json").read_bytes() +
                (source / RUNTIME_CONTRACTS["io.pandbox.runtime.auth-owner-contract"]).read_bytes())):
        raise ValueError("approved runtime recipe and runtime contract disagree")
    return result


def image_identity(images, refs, cut, platform, source, build):
    binary_deps = {}
    for role, image in images.items():
        labels = image.configuration.get("config", {}).get("Labels", {})
        if labels.get(SOURCE_LABEL) != SOURCE_URL:
            raise ValueError("OCI source differs from the approved repository")
        if role in BINARIES:
            if labels.get(REVISION_LABEL) != cut.root or labels.get(VERSION_LABEL) != cut.version:
                raise ValueError("OCI application revision or version differs")
            binary_deps[role] = go_dependencies(file_at(image, BINARIES[role]), platform, build["binaries"][role])
        elif role == "sandbox_base":
            expected = {**recipe_contract(source), PREREQUISITE_LABEL: refs["sandbox_prerequisites"]}
            if any(labels.get(key) != value for key, value in expected.items()):
                raise ValueError("OCI sandbox base protocol or full prerequisite ref differs")
            if cut.purpose == "publication" and (REVISION_LABEL in labels or VERSION_LABEL in labels):
                raise ValueError("public sandbox base carries release-specific metadata")
            base = images["sandbox_prerequisites"]
            if (image.layers[:len(base.layers)] != base.layers or
                    image.diff_ids[:len(base.diff_ids)] != base.diff_ids):
                raise ValueError("public sandbox base does not inherit the verified prerequisite bytes")
            for path in SUPERVISOR_PATHS:
                supervisor = file_at(image, path)
                if (supervisor.digest != "sha256:" + build["binaries"]["supervisor"]["sha256"]
                        or not supervisor.mode & 0o111 or elf_machine(supervisor.data) != ELF_MACHINES[platform]):
                    raise ValueError("sandbox base supervisor differs from the exact native executable")
    return binary_deps


def inspect_license(images, refs, source, upstream, binary_deps):
    """Return evidence the license reviewer pins to these exact platform bytes."""
    license_bytes = (source / LICENSE_NAME).read_bytes()
    proof = {}
    notes = {}
    for role, image in images.items():
        license_file = file_at(image, IMAGE_LICENSE)
        notice = file_at(image, IMAGE_NOTICE)
        if (license_file.data != license_bytes or license_file.mode != 0o444 or notice.mode != 0o444
                or not notice.data.strip() or "\0" in notice.data.decode("utf-8")):
            raise ValueError("missing or changed OCI release license or notices")
        files = {
            path: {"digest": entry.digest, "size": entry.size, "mode": entry.mode}
            for path, entry in image.files.items() if isinstance(entry, LayerFile)
        }
        package_data = {
            path: {"digest": entry.digest, "packages": installed_packages(path, entry.data)}
            for path, entry in image.files.items() if isinstance(entry, LayerFile) and package_metadata(path)
        }
        notes[role] = notice.data
        proof[role] = {
            "ref": refs[role], "filesystem_sha256": sha256(json_bytes(files)), "package_metadata": package_data,
            "third_party_notices_sha256": sha256(notice.data), "go_dependencies": binary_deps.get(role, []),
            "inherited": [base.json() for base in upstream
                          if set(base.layers) & set(zip(image.layers, image.diff_ids))],
        }
    locks = {path: sha256((source / path).read_bytes()) for path in ("web/package-lock.json", "runtime-agent/package-lock.json")
             if (source / path).is_file()}
    return {"roles": proof, "license_sha256": sha256(license_bytes), "dependency_locks": locks}, notes


def installed_packages(path, data):
    if path.endswith("/package.json"):
        item = document(data)
        return [{field: item.get(field) for field in ("name", "version", "license")}]
    if path.endswith("/os-release"):
        return [{key: value.strip('"') for line in data.decode().splitlines()
                 for key, _, value in (line.partition("="),) if key in ("ID", "VERSION_ID")}]
    apk = path == "lib/apk/db/installed"
    fields = {"P": "name", "V": "version", "L": "license"} if apk else {
        "Package": "name", "Version": "version", "Source": "source", "Status": "status"}
    packages = []
    for paragraph in data.decode().split("\n\n"):
        row = {fields[key]: value.strip() for line in paragraph.splitlines()
               for key, _, value in (line.partition(":"),) if key in fields}
        if {"name", "version"} <= row.keys() and row.pop("status", "install ok installed") == "install ok installed":
            packages.append(row)
    return packages


def qualification(approval, platform, audit, *, rehearsal):
    review = approval["platforms"][platform]
    if review.get("payload_sha256") != sha256(json_bytes(audit)):
        raise ValueError("license approval does not cover the verified payload")
    components = review.get("components")
    if rehearsal and components == []:
        return
    require_component_coverage(components, audit)


def require_component_coverage(components, audit):
    if not isinstance(components, list) or not components:
        raise ValueError("missing redistribution qualification")
    components_by_category = {category: set() for category in QUALIFICATION_CATEGORIES}
    for row in components:
        if (row.get("category") not in QUALIFICATION_CATEGORIES or row.get("redistribution_approved") is not True
                or any(not isinstance(row.get(key), str) or not row[key].strip()
                       for key in ("name", "version", "license", "evidence"))):
            raise ValueError("incomplete redistribution qualification")
        components_by_category[row["category"]].add((row["name"], row["version"]))
    if not all(components_by_category.values()):
        raise ValueError("license qualification must include all shipped payload categories")
    inherited = {(item["reference"], item["platform_manifest"]["digest"])
                 for role in audit["roles"].values() for item in role["inherited"]}
    if components_by_category["base-image"] != inherited:
        raise ValueError("license qualification does not cover the inherited upstream images")
    for role in audit["roles"].values():
        for location, metadata in role["package_metadata"].items():
            category = "runtime-dependency" if location.endswith("/package.json") else "system-package"
            observed = {(item["name"], item["version"]) for item in metadata["packages"]
                        if item.get("name") and item.get("version")}
            if not observed <= components_by_category[category]:
                raise ValueError("license qualification omits an observed package")
        dependencies = {(entry["path"], entry["version"]) for entry in role["go_dependencies"]}
        if not dependencies <= components_by_category["runtime-dependency"]:
            raise ValueError("license qualification omits a linked Go dependency")


def archive_notices(notes):
    return b"".join(f"=== {role.replace('_', '-')} ===\n".encode() + notes[role].rstrip() + b"\n\n"
                    for role in ROLES)


def proof_archive(path, descriptor, source, cut, platform, scan, notes):
    selected = public_release.platform_release(descriptor, cut.version, cut.root, "", platform)
    files = public_release.verify_archive(selected, path)
    expected, _ = public_bundle.public_assets(source, notes)
    values = dict(schema=3, kind="public", version=cut.version, source_sha=cut.root, platform=platform,
                  assets_digest=selected.assets_digest, **selected.images)
    installer = "".join(f"{key}={value}\n" for key, value in values.items()).encode("ascii")
    expected["installer.env"] = public_release.BundleFile(installer, False)
    raw = bounded_file(path, public_release.MAX_ARCHIVE_BYTES)
    if (files != expected or public_release.decompress_bundle(raw) !=
            public_release.decompress_bundle(public_bundle.archive_bytes(expected))):
        raise ValueError("release archive is not the exact canonical USTAR projection")
    for name, entry in files.items():
        scan.inspect("archive path", name.encode())
        scan.inspect(name, entry.data)


def platform_payload(store_for_role, leaves, platform, cut, source, build, scan, checked_layers, upstream=()):
    refs = release_refs(leaves)
    approved_sums = {tuple(line.split()) for line in (source / "go.sum").read_text().splitlines()}
    for role, target in BINARIES.items():
        scan.bind_go_checksums(target, build["binaries"][role], approved_sums)
    scan.bind_supervisor(build["binaries"]["supervisor"], platform)
    # Gitleaks misinterprets the public, source-derived auth contract digest as
    # a generic API key. Bind that one value to the expected runtime label.
    key = "io.pandbox.runtime.auth-owner-contract"
    public_labels = {key: recipe_contract(source)[key]}
    inherited = frozenset(layer for base in upstream for layer in base.layers)
    images = {role: verify_image(store_for_role(role), leaves[role], platform, scan, collect_data, checked_layers,
                                 public_labels=public_labels if role == "sandbox_base" else None,
                                 upstream_layers=inherited) for role in ROLES}
    deps = image_identity(images, refs, cut, platform, source, build)
    audit, notes = inspect_license(images, refs, source, upstream, deps)
    return images, refs, audit, notes
