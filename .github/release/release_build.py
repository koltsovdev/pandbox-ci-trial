"""Build one native platform from the approved public Git tree into OCI layouts."""

from dataclasses import dataclass, field
import json
from pathlib import Path
import platform as host
import re
import subprocess
import sys
import tarfile
import tempfile
import time

from release_oci_layout import Layout, read_image, sha256, verify_layer
from release_context import SOURCE_URL, materialize, verify_context


# The signed installer defines the supported platforms and final repositories.
CORE = Path(__file__).resolve().parents[2]
sys.path.insert(0, str(CORE / "deploy"))
from public_release import HTTPSRedirect, IMAGE_REPOSITORIES as REPOSITORIES, PLATFORMS

ROLES = tuple(REPOSITORIES)
NOTICE_ROOT = "usr/share/licenses/pandbox"
NOTICE_NAME = "THIRD_PARTY_NOTICES.txt"
LICENSE_NAME = "LICENSE"
PREREQUISITE_LABEL = "io.pandbox.dependencies.base"
SOURCE_LABEL = "org.opencontainers.image.source"
REVISION_LABEL = "org.opencontainers.image.revision"
VERSION_LABEL = "org.opencontainers.image.version"
EXECUTABLES = {"manager": "pandbox", "tool_worker": "pandbox-tool-worker"}
BASE_RECIPE = "images/sandbox-base/Dockerfile"
MAX_NOTICE_BYTES = 16 * 1024 * 1024
MAX_BINARY_PROOF_BYTES = 2 * 1024 * 1024
ENGINE_INFO_TIMEOUT = 10
UPSTREAM = re.compile(r"(?<![\w/.-])[a-z0-9][a-z0-9./:_-]*@sha256:[a-f0-9]{64}(?![a-f0-9])")


@dataclass(frozen=True)
class Stage:
    name: str
    recipe: str
    target: str = ""
    inputs: dict = field(default_factory=dict)
    arguments: dict = field(default_factory=dict)

    @property
    def public(self):
        return self.name in ROLES


STAGES = (
    Stage("go_runtime", "images/go-artifacts/Dockerfile", "runtime-helpers"),
    Stage("go", "images/go-artifacts/Dockerfile", "production-artifacts",
          arguments={"GO_PRODUCT_STAGE": "product-source"}),
    Stage("xterm", "images/xterm-artifacts/Dockerfile"),
    Stage("web", "Dockerfile", "web-artifact-output", {"XTERM_ARTIFACT_IMAGE": "xterm"}),
    Stage("worker_prerequisites", "Dockerfile", "worker-prerequisites"),
    Stage("sandbox_prerequisites", BASE_RECIPE, "prerequisites"),
    Stage("sandbox_base", BASE_RECIPE,
          inputs={"PREREQUISITE_IMAGE": "sandbox_prerequisites", "GO_ARTIFACT_IMAGE": "go_runtime",
                  "XTERM_ARTIFACT_IMAGE": "xterm"}),
    Stage("manager", "Dockerfile", "pandbox",
          {"GO_ARTIFACT_IMAGE": "go", "WEB_ARTIFACT_IMAGE": "web"}),
    Stage("tool_worker", "Dockerfile", "tool-worker",
          {"GO_ARTIFACT_IMAGE": "go", "WORKER_PREREQUISITE_IMAGE": "worker_prerequisites"}),
)


def json_bytes(value):
    return (json.dumps(value, sort_keys=True, separators=(",", ":"), ensure_ascii=True) + "\n").encode()


def write_new(path, data):
    with path.open("xb") as destination:
        destination.write(data)


def bounded_file(path, limit):
    if path.is_symlink() or not path.is_file():
        raise ValueError("release input must be a regular file")
    with path.open("rb") as stream:
        data = stream.read(limit + 1)
    if not 0 < len(data) <= limit:
        raise ValueError("release input size is out of range")
    return data


def upstream_references(context):
    return sorted({ref for stage in STAGES for ref in UPSTREAM.findall((context / stage.recipe).read_text())})


def notice_text(data):
    if not 0 < len(data) <= MAX_NOTICE_BYTES or "\0" in data.decode("utf-8") or not data.strip():
        raise ValueError("third-party notices must be nonempty UTF-8 text")
    return data


def notice_bytes(path):
    return notice_text(bounded_file(path, MAX_NOTICE_BYTES))


def release_refs(descriptors):
    if descriptors.keys() != REPOSITORIES.keys():
        raise ValueError("all four public release image roles are required")
    return {role: REPOSITORIES[role] + "@" + descriptors[role].digest for role in ROLES}


def stage_recipe(stage, root):
    recipe = (root / stage.recipe).read_bytes()
    if stage.name == "go":
        return recipe + b"""
FROM revision AS release-native-evidence
RUN set -eu; mkdir /binary-proof; cd /out; \\
    for binary in pandbox pandbox-tool-worker; do \\
        sha256sum "$binary" > "/binary-proof/$binary.sha256"; \\
        "./$binary" version --output=json > "/binary-proof/$binary.identity.json"; \\
        go version -m -json "$binary" > "/binary-proof/$binary.modules.json"; \\
    done; \\
    sha256sum pandbox-supervisor > /binary-proof/pandbox-supervisor.sha256; \\
    go version -m -json pandbox-supervisor > /binary-proof/pandbox-supervisor.modules.json
FROM production-artifacts AS release-binary-proof
COPY --from=release-native-evidence /binary-proof/ /opt/pandbox/release-proof/
"""
    if not stage.public:
        return recipe
    # Add the notices to the public output while retaining the product recipe
    # for the corresponding Manager, worker and runtime stage.
    append = []
    if stage.target:
        append.append(f"FROM {stage.target} AS public-output")
    if stage.name == "sandbox_prerequisites":
        append += ["ARG PANDBOX_SOURCE", f"LABEL {SOURCE_LABEL}=$PANDBOX_SOURCE"]
    append.append(f"COPY --from=release_notices --chown=0:0 --chmod=0444 /{LICENSE_NAME} /{NOTICE_NAME} /{NOTICE_ROOT}/")
    return recipe.rstrip(b"\n") + b"\n\n" + ("\n".join(append) + "\n").encode()


def stage_command(stage, platform, cut, context, layouts, built, notices, builder):
    output = layouts / stage.name
    exporter = f"type=oci,dest={output},tar=false,oci-mediatypes=true,compression=gzip"
    if stage.name in ("go_runtime", "sandbox_prerequisites", "sandbox_base"):
        exporter += ",rewrite-timestamp=true"
    arguments = {"PANDBOX_SOURCE": SOURCE_URL, "SOURCE_DATE_EPOCH": "0", **stage.arguments}
    if stage.name in ("go", "manager", "tool_worker"):
        arguments.update(PANDBOX_REVISION=cut.root, PANDBOX_VERSION=cut.version)
    if stage.name == "sandbox_base":
        prerequisite = built["sandbox_prerequisites"].digest
        arguments["PREREQUISITE_DIGEST"] = REPOSITORIES["sandbox_prerequisites"] + "@" + prerequisite
    command = ["docker", "buildx", "build", "--builder", builder, "--platform", platform,
               "--progress", "plain", "--provenance=false", "--sbom=false",
               "--output", exporter,
               "--file", "-"]
    if stage.target and not stage.public:
        command += ["--target", "release-binary-proof" if stage.name == "go" else stage.target]
    for variable, dependency in stage.inputs.items():
        name = "release_" + dependency
        arguments[variable] = name
        command += ["--build-context", f"{name}=oci-layout://{layouts / dependency}@{built[dependency].digest}"]
    if stage.public:
        command += ["--build-context", f"release_notices={notices / stage.name}"]
    for key, value in sorted(arguments.items()):
        command += ["--build-arg", f"{key}={value}"]
    return [*command, str(context)]


def native_engine(platform, *, linux_host=False):
    operating_system, arch = host.system(), host.machine()
    expected = {"linux/amd64": ("Linux", {"amd64", "x86_64"}), "linux/arm64": ("Darwin", {"arm64", "aarch64"})}
    if linux_host:
        expected["linux/arm64"] = ("Linux", {"arm64", "aarch64"})
    if platform not in expected or operating_system != expected[platform][0] or arch not in expected[platform][1]:
        raise ValueError("public builds require the designated native host")
    data = subprocess.check_output(["docker", "info", "--format", "{{json .}}"], timeout=ENGINE_INFO_TIMEOUT)
    info = json.loads(data)
    if info.get("OSType") != "linux" or info.get("Architecture") not in expected[platform][1] or not info.get("ID"):
        raise ValueError("public build requires a native Linux Engine")
    return info["ID"]


def check_prerequisite(layout, leaf, platform):
    image = read_image(layout, leaf, platform)
    if image.configuration.get("config", {}).get("Labels", {}).get(SOURCE_LABEL) != SOURCE_URL:
        raise ValueError("sandbox prerequisite source identity differs")
    for layer, diff_id in zip(image.layers, image.diff_ids):
        verify_layer(layout, layer, diff_id, None)


def check_binary_receipt(value, platform, cut):
    if not isinstance(value, dict) or value.keys() != EXECUTABLES.keys() | {"supervisor"}:
        raise ValueError("release build receipt must cover both product binaries")
    expected = {"revision": cut.root, "source": SOURCE_URL, "version": cut.version, "platform": platform}
    for role in EXECUTABLES:
        item = value[role]
        if (item.keys() != {"identity", "sha256", "dependencies"} or item["identity"] != expected
                or not re.fullmatch(r"[a-f0-9]{64}", item["sha256"]) or not isinstance(item["dependencies"], list)
                or any(set(dep) != {"path", "version", "sum"} or not all(isinstance(part, str) for part in dep.values())
                       for dep in item["dependencies"])):
            raise ValueError("native product executable identity differs")
    supervisor = value["supervisor"]
    if (supervisor.keys() != {"sha256", "toolchain"} or not re.fullmatch(r"[a-f0-9]{64}", supervisor["sha256"])
            or not re.fullmatch(r"go[0-9]+\.[0-9]+\.[0-9]+", supervisor["toolchain"])):
        raise ValueError("native supervisor toolchain evidence is invalid")


def binary_proof_file(archive, name):
    entry = archive.getmember("opt/pandbox/release-proof/" + name)
    if not entry.isfile() or not 0 < entry.size < MAX_BINARY_PROOF_BYTES:
        raise ValueError("invalid native binary identity evidence")
    with archive.extractfile(entry) as stream:
        return stream.read()


def binary_receipt(layout, leaf, platform, cut):
    image = read_image(layout, leaf, platform)
    proof = {}
    with tempfile.TemporaryFile() as expanded:
        verify_layer(layout, image.layers[-1], image.diff_ids[-1], expanded)
        with tarfile.open(fileobj=expanded) as archive:
            for role, name in {**EXECUTABLES, "supervisor": "pandbox-supervisor"}.items():
                digest, filename = binary_proof_file(archive, name + ".sha256").decode("ascii").split()
                if filename != name:
                    raise ValueError("native binary digest names the wrong executable")
                metadata = json.loads(binary_proof_file(archive, name + ".modules.json"))
                settings = {item["Key"]: item["Value"] for item in metadata["Settings"]}
                if settings.get("GOOS") != "linux" or settings.get("GOARCH") != platform.split("/")[1]:
                    raise ValueError("native Go build info names the wrong platform")
                if role == "supervisor":
                    proof[role] = {"sha256": digest, "toolchain": metadata["GoVersion"]}
                    continue
                proof[role] = {
                    "identity": json.loads(binary_proof_file(archive, name + ".identity.json")), "sha256": digest,
                    "dependencies": [{"path": dep["Path"], "version": dep["Version"], "sum": dep.get("Sum", "")}
                                     for dep in metadata.get("Deps") or []],
                }
    check_binary_receipt(proof, platform, cut)
    return proof


def assemble_platform(repo, cut, entries, platform, notice_input, output, builder,
                      observe_engine, expected_engine, producer, *, log=None):
    engine = observe_engine()
    if engine != expected_engine:
        raise ValueError("native release Engine differs from the admitted Engine")
    output = output.resolve()
    output.mkdir(mode=0o700)
    context, layouts, notices = (output / name for name in ("context", "layouts", "notices"))
    inventory = materialize(repo, entries, context, production=True)
    upstream = upstream_references(context)
    for directory in (layouts, notices):
        directory.mkdir()
    license_bytes = bounded_file(context / LICENSE_NAME, MAX_NOTICE_BYTES)
    for role in ROLES:
        destination = notices / role
        destination.mkdir()
        write_new(destination / LICENSE_NAME, license_bytes)
        write_new(destination / NOTICE_NAME, notice_bytes(notice_input / (role + ".txt")))
    built = {}
    timings = {}
    binaries = None
    for stage in STAGES:
        start = time.monotonic()
        verify_context(context, inventory)
        command = stage_command(stage, platform, cut, context, layouts, built, notices, builder)
        subprocess.run(command, input=stage_recipe(stage, context), check=True, stdout=log,
                       stderr=subprocess.STDOUT if log is not None else None)
        layout = Layout(layouts / stage.name)
        built[stage.name] = layout.leaf()
        if stage.name == "sandbox_prerequisites":
            check_prerequisite(layout, built[stage.name], platform)
        elif stage.name == "go":
            binaries = binary_receipt(layout, built[stage.name], platform, cut)
        timings[stage.name] = round(time.monotonic() - start, 2)
    verify_context(context, inventory)
    if observe_engine() != engine:
        raise ValueError("release Engine identity changed")
    leaves = {role: built[role] for role in ROLES}
    receipt = {
        "schema": 1, "source": cut.root, "tree": cut.tree, "version": cut.version,
        "platform": platform, "producer": producer, "inputs": upstream,
        "build_context_sha256": sha256(json_bytes(inventory)),
        "binaries": binaries,
        "outputs": {role: leaves[role].json() for role in ROLES},
        "stage_seconds": timings,
    }
    write_new(output / "build-receipt.json", json_bytes(receipt))
    return receipt
