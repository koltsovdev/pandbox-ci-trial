"""Notice evidence for one native platform, from one build.

Builds the four public release images (manager, tool_worker, sandbox_base, sandbox_prerequisites) from a
product commit with the production release builder, then reports from that build: the four leaf digests;
each image's third-party notice, read by production platform_payload as the release audit reads it, against
the one notice file production reads from the product commit; and the installer archive production packages
with that file, read by the current reader and by the v0.1.1 reader, against the same file.

No images, installer, raw file contents or release assets are published. The job's own log and one small
JSON report artifact are uploaded to its run. No tag, no release, no signing or key of any kind, no
registry push, no token.

Substitutions, each failing closed:
1. release_native.exact_ci, which looks up a successful main CI push run of a tagged commit, returns this
   run's own id and attempt, only for the candidate built here and only once. There is no tag and no main
   CI run for the product commit, and no GitHub API call is made.
2. The candidate comes from the product commit, not from a tag event. Candidate.verify_live, the
   release_native entry point and the release_trial functions raise if reached; the build path does not
   reach them.

Usage: notice_evidence.py --repo DIR --platform linux/arm64 --builder NAME --product-tree OID
                          --version vX.Y.Z --work DIR --report FILE
"""

import argparse
from collections import deque
from dataclasses import asdict
import hashlib
import importlib.util
import json
import os
from pathlib import Path
import platform as host
import re
import subprocess
import sys
import tempfile
import time
from types import SimpleNamespace

MACHINES = {"linux/arm64": ("aarch64", "arm64"), "linux/amd64": ("x86_64", "amd64")}
STEPS = ("environment", "candidate", "build", "leaves", "notices", "installer", "report")
READER_PATH = "deploy/public_release.py"
# The installer archive's notice, the path deploy/public_bundle.py packages the tagged notice file at.
ARCHIVE_NOTICE = "deploy/third-party-notices.txt"
# deploy/public_release.py of the public tag v0.1.1.
V011_READER_BLOB = "d3c82ecb268d0749c5d886a24825a9a6fefc7ac5"
V011_SOURCE = ("https://github.com/koltsovdev/pandbox.git", "refs/tags/v0.1.1")
REPORT_LIMIT = 512 * 1024

# Build failure labels: recognised in native-build.log on the runner; the matching line is never printed.
BUILD_SIGNATURES = (
    (re.compile(rb"no space left on device", re.I), "no space left"),
    (re.compile(rb"temporary failure in name resolution|no such host|server misbehaving|could not resolve host|"
                rb"name or service not known", re.I), "DNS lookup failed"),
    (re.compile(rb"x509: |tls: failed to verify|certificate verify failed|ssl certificate problem", re.I),
     "TLS verification failed"),
    (re.compile(rb"429 too many requests|toomanyrequests", re.I), "HTTP 429"),
    (re.compile(rb"50[0234] (internal server error|bad gateway|service unavailable|gateway time-?out)", re.I), "HTTP 5xx"),
    (re.compile(rb"connection reset by peer", re.I), "connection reset"),
    (re.compile(rb"i/o timeout|context deadline exceeded|tls handshake timeout", re.I), "network timeout"),
    (re.compile(rb"unexpected eof", re.I), "connection closed early"),
    (re.compile(rb"signal: killed|exit code: 137|out of memory|\boom\b", re.I), "killed or out of memory"),
)
BUILD_CAUSE_UNKNOWN = "build command failed; cause undetermined"
BUILD_LOG_LINES = 400

# Literal sentences of the release modules this job calls and of the installer reader (raise statements with a
# constant message, at the product tree). A production exception's message is printed only if it is one of these;
# otherwise its class only.
PRODUCTION_SENTENCES = frozenset({
    'Compose project name must use lowercase letters or digits, separated by hyphens or up to two underscores',
    'Docker Desktop installation ownership differs',
    'OCI JSON contains a nonstandard constant',
    'OCI JSON object required',
    'OCI JSON size is out of range',
    'OCI application revision or version differs',
    'OCI build output must contain exactly one leaf',
    'OCI config platform differs',
    'OCI expanded layer exceeds the proof limit',
    'OCI layer diffID differs',
    'OCI layout object must be a regular file',
    'OCI layout object path is not owned by the staging layout',
    'OCI object size or digest differs',
    'OCI object transport redirected',
    'OCI object was truncated',
    'OCI root filesystem differs from the layer graph',
    'OCI sandbox base protocol or full prerequisite ref differs',
    'OCI source differs from the approved repository',
    'OCI tar entry exceeds the proof limit',
    'OCI tar member was truncated',
    'OCI tar metadata exceeds the proof limit',
    'OCI transport could not read a pinned object',
    'OCI transport response does not match its descriptor',
    'OpenSSL could not verify the release signature',
    'a locked installation state directory is required',
    'a public release tag must be vMAJOR.MINOR.PATCH',
    'a wildcard bind requires an explicit --public-url',
    'all four public release image roles are required',
    'approved runtime recipe and runtime contract disagree',
    'approved upstream must resolve one exact native leaf',
    'archive entries do not match the release asset inventory',
    'build layout leaf differs from its receipt',
    'canonical Manager volume list has an unexpected layout',
    'could not inspect the local Docker Engine',
    'could not read approved Git object',
    'could not verify the release Git objects',
    'deployment asset digest mismatch',
    'duplicate JSON field',
    'duplicate JSON object key',
    'duplicate OCI layer path',
    'duplicate OCI tar extension field',
    'duplicate release archive entry',
    'expected a runnable OCI leaf without foreign descriptors',
    'foreign public release build receipt',
    'image notices differ from the tagged notice file',
    'incomplete or duplicate release asset inventory',
    'installer.env checksum mismatch',
    'invalid Docker Engine identity',
    'invalid Docker context',
    'invalid Ed25519 signature encoding',
    'invalid OCI PAX record',
    'invalid OCI PAX record length',
    'invalid OCI layer count',
    'invalid OCI tar padding',
    'invalid OCI tar terminator',
    'invalid anonymous registry token',
    'invalid native binary identity evidence',
    'invalid native release builder name',
    'invalid or duplicate signature key ID',
    'invalid private OCI transport',
    'invalid public installer.env',
    'invalid public release tag or platform',
    'invalid public release version, identity, platform or archive name',
    'invalid release Git object',
    'invalid release SHA-256',
    'invalid release archive size',
    'invalid release asset inventory',
    'invalid release gzip length or trailing data',
    'invalid release gzip stream',
    'invalid release manifest size',
    'invalid release source SHA',
    'invalid release tar EOF or trailing data',
    'invalid release tar entry size or padding',
    'invalid release tar header',
    'invalid saved public release identity',
    'invalid signature envelope',
    'invalid signature envelope size',
    'live release tag differs from the event',
    'manifest version does not match the requested tag',
    'missing Actions attempt identity',
    'missing or changed OCI release license or notices',
    'missing release asset inventory',
    'missing release tar EOF',
    'native Go build info names the wrong platform',
    'native audit output already exists',
    'native binary digest names the wrong executable',
    'native build differs from the admitted release',
    'native build upstream pins differ from the approved recipes',
    'native product executable identity differs',
    'native release Engine differs from the admitted Engine',
    'native supervisor toolchain evidence is invalid',
    'owner must be 3–64 letters, numbers, dots, underscores or hyphens',
    'port must be between 1 and 65535',
    'private gateway references remain in the public Compose file',
    'public URL must be an HTTP(S) origin without credentials',
    'public build context differs from the approved inputs',
    'public build requires a native Linux Engine',
    'public builds require the designated native host',
    'public deployment needs third-party notices',
    'public installation requires a local Docker socket',
    'public installation requires a native AMD64 or ARM64 Engine',
    'public installation requires rootful Linux Docker Engine 28+ and cgroup v2',
    'public installer.env does not match the signed manifest',
    'public release archive is too large',
    'public release source read stopped early',
    'public runtime recipe must declare a single contract label',
    'public sandbox base carries release-specific metadata',
    'public sandbox base does not inherit the verified prerequisite bytes',
    'public state directory and its ancestors must be owned and protected against replacement',
    'public state directory requires an owned directory under a shared ancestor',
    'public update input exceeds its limit',
    'public update input is not protected or exceeds its limit',
    'public upstream manifest differs from its approved pin',
    'release Engine identity changed',
    'release archive checksum mismatch',
    'release archive is not the exact canonical USTAR projection',
    'release archive names must be distinct',
    'release archive size mismatch',
    'release binary differs from the native identity evidence',
    'release build receipt must cover both product binaries',
    'release checkout requires full public history',
    'release checkout, annotated tag and workflow must match',
    'release downloads require HTTPS without URL credentials',
    'release event is too large',
    'release event must be the creation of the annotated tag',
    'release has no valid signature from a trusted key',
    'release image is missing a required regular file',
    'release input must be a regular file',
    'release input size is out of range',
    'release recipe uses an unapproved upstream repository',
    'release requires a protected tag push in the allowed repository',
    'release requires a version tag from v0.1.1',
    'release selection differs from the verified manifest',
    'release staging must be an owned private directory',
    'release tag must descend from the published source root',
    'release tar entries must use USTAR',
    'release tar numeric fields must use ASCII octal',
    'run the saved installer as the Docker Desktop installation owner',
    'sandbox base supervisor differs from the exact native executable',
    'sandbox prerequisite source identity differs',
    'saved release archive directory does not match its identity',
    'saved release archive directory is not protected',
    'saved release archive is not regular',
    'saved signed release differs from its installation receipt',
    'saved signed release has an incomplete or unexpected inventory',
    'staged bytes differ from the verified release',
    'state directory must be an absolute, normalized path under a dedicated directory',
    'the audit requires an output directory',
    'the tagged source has no regular third-party notice',
    'third-party notices must be nonempty UTF-8 text',
    'this signed installation package does not include public maintenance',
    'too many physical OCI tar entries',
    'truncated V1 source blob',
    'trusted key is not an Ed25519 DER public key',
    'unable to read a V1 source blob',
    'unexpected bytes after OCI tar terminator',
    'unexpected public upstream manifest envelope',
    'unexpected staged deployment assets',
    'unexpected staged release content',
    'unsafe OCI layer path',
    'unsafe public build context entry',
    'unsafe release archive basename',
    'unsafe release archive entry',
    'unsupported ELF identity',
    'unsupported ELF payload',
    'unsupported OCI PAX record',
    'unsupported OCI object descriptor',
    'unsupported OCI tar entry type',
    'unsupported public release source path or mode',
    'unsupported release manifest schema',
    'unsupported release platform',
    'use the saved installer for this public installation',
})

P = SimpleNamespace()


class Stop(ValueError):
    """A check of this script failed."""


class Unexpected(BaseException):
    """A substituted or guarded function was reached; production code cannot catch this."""



def load_production(repo):
    """Import the product's own release modules from the checked-out product commit."""
    sys.path.insert(0, str(Path(repo) / ".github/release"))
    import release_native
    import release_trial
    from release_artifacts import (IMAGE_NOTICE, expected_build, platform_payload, proof_archive, public_bundle,
                                   public_release)
    from release_build import ROLES, STAGES, bounded_file, json_bytes, upstream_references
    from release_context import materialize, source_entries
    from release_oci_layout import MAX_JSON_BYTES, Layout, document, sha256
    from release_tag import REPOSITORIES, VERSION, WORKFLOW, ReleaseTag
    from release_upstream import resolve_upstream
    P.__dict__.update({name: value for name, value in locals().items() if name != "repo"})
    return P


# ---------------------------------------------------------------------------------------------- output


def say(step, **values):
    print(f"evidence step={step} " + " ".join(f"{key}={value}" for key, value in values.items()), flush=True)


def compact(value):
    return json.dumps(value, sort_keys=True, separators=(",", ":"))


def hexdigest(data):
    return hashlib.sha256(data).hexdigest()


def git_bytes(repo, *args):
    return subprocess.run(["git", "--no-replace-objects", "-c", f"safe.directory={Path(repo).resolve()}",
                           "-C", str(repo), *args], check=True, capture_output=True, timeout=120,
                          env={"PATH": os.environ.get("PATH", "/usr/bin:/bin"), "HOME": os.devnull,
                               "GIT_CONFIG_NOSYSTEM": "1", "GIT_CONFIG_GLOBAL": os.devnull,
                               "GIT_TERMINAL_PROMPT": "0"}).stdout


def git_text(repo, *args):
    return git_bytes(repo, *args).decode("ascii").strip()


def blob_id(data):
    return hashlib.sha1(b"blob %d\0" % len(data) + data).hexdigest()


def opaque(text):
    """A string that may not be printed: its length and its sha256."""
    return {"chars": len(text), "sha256": hexdigest(text.encode("utf-8", "surrogateescape"))}


def known_sentence(error):
    """The exception's message if it is a literal production sentence; otherwise None."""
    message = str(error)
    return message if message in PRODUCTION_SENTENCES else None


def build_causes(log):
    """Fixed labels for the signatures found in the last BUILD_LOG_LINES lines of the build log. The log's
    lines are never printed or stored."""
    try:
        with open(log, "rb") as stream:
            lines = deque(stream, maxlen=BUILD_LOG_LINES)
    except OSError:
        return []
    return [label for pattern, label in BUILD_SIGNATURES if any(pattern.search(line) for line in lines)]


def build_failure(release, error):
    """Stage, exit status, exception class and fixed cause labels of a failed production build."""
    layouts = release / "native" / "layouts"
    if not layouts.is_dir():
        stage = "before the stages"
    else:
        stage = next((stage.name for stage in P.STAGES if not (layouts / stage.name / "index.json").is_file()),
                     "after the stages")
    status = error.returncode if isinstance(error, subprocess.CalledProcessError) else "none"
    causes = build_causes(release / "native-build.log") or [BUILD_CAUSE_UNKNOWN]
    say("build-failure", stage=stage.replace(" ", "_"), exit_status=status, error_type=type(error).__name__,
        causes=compact(causes))
    return f"build failed: stage={stage} exit_status={status} error_type={type(error).__name__} cause={'; '.join(causes)}"


INSTALLER_ENV = {"source_sha": re.compile(r"[0-9a-f]{40}"), "version": re.compile(r"v[0-9]+\.[0-9]+\.[0-9]+"),
                 "platform": re.compile(r"linux/(?:amd64|arm64)"), "assets_digest": re.compile(r"(?:sha256:)?[0-9a-f]{64}")}


def installer_env(env):
    """The four installer.env values the sealed manifest check needs, each literal only in its fixed shape."""
    return {key: (env[key] if pattern.fullmatch(env[key]) else opaque(env[key])) if key in env else None
            for key, pattern in INSTALLER_ENV.items()}



# ----------------------------------------------------------------------------------------- the steps


class Run:
    def __init__(self, args):
        self.args = args
        self.repo = Path(args.repo).resolve()
        self.platform = args.platform
        self.work = Path(args.work)
        self.expected = STEPS
        self.ran = []
        self.failures, self.findings = [], []
        self.report = {"schema": 2, "platform": args.platform,
                       "boundary": "No images, installer, raw file contents or release assets are published. "
                                   "This report and the job log are uploaded to the run.",
                       "steps": {}}
        self.exact_ci_calls = 0

    def step(self, name, function):
        if name not in self.expected:
            raise Stop(f"step {name} is not expected")
        started = time.monotonic()
        count = function()
        seconds = round(time.monotonic() - started, 2)
        if not isinstance(count, int) or count <= 0:
            raise Stop(f"step {name} counted nothing")
        self.report["steps"][name] = {"count": count, "seconds": seconds}
        self.ran.append(name)
        say(name, count=count, seconds=seconds)

    # S1
    def environment(self):
        machine = host.machine()
        if host.system() != "Linux" or machine not in MACHINES.get(self.platform, ()):
            raise Stop("the runner does not match the platform argument")
        if sys.version_info < (3, 11) or not hasattr(hashlib, "file_digest"):
            raise Stop("the interpreter lacks hashlib.file_digest")
        forbidden = sorted(key for key in os.environ if key == "GITHUB_TOKEN" or key.startswith("PANDBOX_"))
        if forbidden:
            raise Stop("forbidden environment variable present")
        engine = P.release_native.native_engine(self.platform, linux_host=True)
        self.report["environment"] = {"machine": machine, "python": sys.version.split()[0], "engine_id": engine,
                                      "import_substitution": False}
        say("environment", machine=machine, python=sys.version.split()[0], engine=engine)
        return 1

    # S2
    def candidate(self):
        repo, args = self.repo, self.args
        head = git_text(repo, "rev-parse", "HEAD")
        tree = git_text(repo, "rev-parse", "HEAD^{tree}")
        if tree != args.product_tree:
            raise Stop("the product commit's tree differs from the expected tree")
        if git_text(repo, "rev-list", "--parents", "-n", "1", "HEAD") != head:
            raise Stop("the product commit must have no parent")
        if git_bytes(repo, "status", "--porcelain", "--untracked-files=all").strip():
            raise Stop("the product checkout is not clean")
        if not P.VERSION.fullmatch(args.version):
            raise Stop("invalid version")
        repository = os.environ.get("GITHUB_REPOSITORY", "")
        numbers = [os.environ.get(key, "") for key in ("GITHUB_REPOSITORY_ID", "GITHUB_RUN_ID", "GITHUB_RUN_ATTEMPT")]
        if not all(re.fullmatch(r"[1-9][0-9]{0,19}", value) for value in numbers):
            raise Stop("missing Actions run identity")
        repository_id, run_id, attempt = map(int, numbers)
        if P.REPOSITORIES.get(repository) != repository_id:
            raise Stop("repository identity differs")
        workflow_sha256 = hexdigest(git_bytes(repo, "show", f"{head}:{P.WORKFLOW}"))

        class Candidate(P.ReleaseTag):
            def verify_live(self, _repo):
                raise Unexpected("Candidate.verify_live")

        self.tag = Candidate(repository, repository_id, run_id, attempt, args.version, "0" * 40, head, tree,
                             workflow_sha256)
        self.entries = P.source_entries(repo, tree)
        self.report["candidate"] = {**asdict(self.tag), "rehearsal": self.tag.rehearsal,
                                    "note": "tag_object is zero: there is no tag"}
        say("candidate", product=head, tree=tree, identity=compact(asdict(self.tag)))
        return len(self.entries)

    def guard(self):
        """Install substitution 1 and the guards of substitution 2."""

        def exact_ci(tag):
            if tag is not self.tag:
                raise Unexpected("exact_ci for a foreign candidate")
            self.exact_ci_calls += 1
            if self.exact_ci_calls != 1:
                raise Unexpected("exact_ci called twice")
            return {"run_id": tag.run_id, "run_attempt": tag.run_attempt}

        def refuse(name):
            def refused(*_args, **_options):
                raise Unexpected(name)
            return refused

        P.release_native.exact_ci = exact_ci
        P.release_native.main = refuse("release_native.main")
        for name in ("build", "audit", "sign", "promote"):
            if hasattr(P.release_trial, name):
                setattr(P.release_trial, name, refuse("release_trial." + name))

    # S3
    def build(self):
        self.guard()
        release = self.work / "release"
        try:
            P.release_native.build(self.repo, self.tag, self.platform, release, self.args.builder)
        except Exception as error:
            self.failures.append(build_failure(release, error))
            raise
        if self.exact_ci_calls != 1:
            raise Stop("exact_ci stand-in was not called exactly once")
        self.raw_receipt = P.bounded_file(release / "native/build-receipt.json", P.MAX_JSON_BYTES)
        self.receipt = P.document(self.raw_receipt)
        evidence = P.document(P.bounded_file(release / "build-evidence.json", P.MAX_JSON_BYTES))
        if (self.receipt["producer"] != asdict(self.tag) or evidence["build_sha256"] != P.sha256(self.raw_receipt)
                or evidence["ci"] != {"run_id": self.tag.run_id, "run_attempt": self.tag.run_attempt}):
            raise Stop("the build receipt differs from the candidate")
        stages = self.receipt["stage_seconds"]
        # json_bytes sorts keys, so the receipt lists the stages by name, not in build order.
        if sorted(stages) != sorted(stage.name for stage in P.STAGES):
            raise Stop("the build did not run every production stage")
        # The one notice file production reads from the product commit, for every image and the installer.
        self.notice = P.release_native.tagged_notice(self.repo, self.tag)
        self.report["build"] = {"receipt_sha256": P.sha256(self.raw_receipt), "stage_seconds": stages,
                                "exact_ci_stand_in": {"calls": self.exact_ci_calls, "value": evidence["ci"],
                                                      "note": "this run's own id, not a CI verification"},
                                "tagged_notice": {"sha256": hexdigest(self.notice), "size": len(self.notice)}}
        say("build", stages=compact(stages))
        return len(stages)

    # S4
    def leaves(self):
        scratch = self.work / "check"
        scratch.mkdir(mode=0o700)
        self.tree_dir = scratch / "source"
        P.materialize(self.repo, self.entries, self.tree_dir)
        context = P.materialize(self.repo, self.entries, scratch / "context", production=True)
        references = P.upstream_references(self.tree_dir)
        self.source = SimpleNamespace(root=self.tag.source, tree=self.tag.tree, version=self.tag.version,
                                      purpose="publication")
        self.leaf = P.expected_build(self.receipt, self.source, self.platform, P.sha256(P.json_bytes(context)),
                                     references)
        self.stores = {role: P.Layout(self.work / "release/native/layouts" / role) for role in P.ROLES}
        for role in P.ROLES:
            if self.stores[role].leaf() != self.leaf[role]:
                raise Stop(f"layout leaf differs from the build receipt: {role}")
        self.upstream = P.resolve_upstream(references, self.platform)
        self.report["leaves"] = {role: self.leaf[role].json() for role in P.ROLES}
        for role in P.ROLES:
            say("leaves", role=role, digest=self.leaf[role].digest, size=self.leaf[role].size)
        return len(self.leaf)

    # S5
    def notices(self):
        """Each image's notice as production platform_payload reads it for the release audit (a regular file
        of mode 0444 in the verified image), against the tagged file; then the installer archive production
        packages with that file, checked by production proof_archive."""
        images, refs, inventory, notes = P.platform_payload(self.stores.__getitem__, self.leaf, self.platform,
                                                            self.source, self.tree_dir, self.receipt, {},
                                                            self.upstream)
        result = {}
        for role in P.ROLES:
            equal = notes[role] == self.notice
            result[role] = {"path": P.IMAGE_NOTICE, "sha256": hexdigest(notes[role]), "size": len(notes[role]),
                            "equal_to_tagged": equal}
            if not equal:
                self.failures.append(f"image notice differs from the tagged notice: {role}")
            say("notices", role=role, sha256=result[role]["sha256"], size=result[role]["size"], equal_to_tagged=equal)
        self.archive = self.work / f"pandbox-{self.tag.version}-{self.platform.replace('/', '-')}.tar.gz"
        self.entry = P.public_bundle.public_package(self.tree_dir, self.archive, self.tag.version, self.tag.source,
                                                    self.platform, refs, notices=self.notice)
        P.proof_archive(self.archive, self.entry, self.tree_dir, self.source, self.platform, self.notice)
        self.report["notices"] = {"roles": result, "payload_sha256": P.sha256(P.json_bytes(inventory)),
                                  "images": {role: images[role].closure() for role in P.ROLES}}
        return len(result)

    # S6
    def installer(self):
        current_selected = P.public_release.platform_release(self.entry, self.tag.version, self.tag.source, "",
                                                             self.platform)
        current = P.public_release.verify_archive(current_selected, self.archive)
        expected = self.notice
        tree_reader = git_text(self.repo, "rev-parse", f"{self.tag.tree}:{READER_PATH}")
        loaded_blob = blob_id(Path(P.public_release.__file__).read_bytes())
        if tree_reader == V011_READER_BLOB:
            reader_source, data = "product tree", git_bytes(self.repo, "cat-file", "blob", V011_READER_BLOB)
        else:
            reader_source, data = "public tag v0.1.1", self.fetch_v011()
        if blob_id(data) != V011_READER_BLOB:
            raise Stop("the v0.1.1 reader differs from its pinned blob")
        directory = Path(tempfile.mkdtemp(dir=self.work))
        (directory / "public_release_v011.py").write_bytes(data)
        spec = importlib.util.spec_from_file_location("public_release_v011", directory / "public_release_v011.py")
        reader = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(reader)
        selected = reader.platform_release(self.entry, self.tag.version, self.tag.source, "", self.platform)
        files = reader.verify_archive(selected, self.archive)
        env = dict(line.split("=", 1) for line in files["installer.env"].data.decode("ascii").splitlines() if "=" in line)
        archive_bytes = self.archive.read_bytes()
        result = {
            "archive_name": self.archive.name, "archive_sha256": hexdigest(archive_bytes), "archive_size": len(archive_bytes),
            "platform_entry": self.entry, "installer_env": installer_env(env),
            "current_reader": {"blob": loaded_blob, "notice_sha256": hexdigest(current[ARCHIVE_NOTICE].data),
                               "notice_size": len(current[ARCHIVE_NOTICE].data),
                               "equal_to_tagged_notice": current[ARCHIVE_NOTICE].data == expected},
            "v011_reader": {"blob": V011_READER_BLOB, "source": reader_source, "files": len(files),
                            "notice_sha256": hexdigest(files[ARCHIVE_NOTICE].data),
                            "equal_to_tagged_notice": files[ARCHIVE_NOTICE].data == expected},
            "not_checked": "the signed manifest: no key of any kind is used in this job"}
        if not (result["current_reader"]["equal_to_tagged_notice"]
                and result["v011_reader"]["equal_to_tagged_notice"]):
            self.failures.append("installer notice differs from the tagged notice")
        if env.get("source_sha") != self.tag.source or env.get("version") != self.tag.version:
            self.failures.append("installer.env differs from the candidate")
        self.report["installer"] = result
        say("installer", archive=self.archive.name, archive_sha256=result["archive_sha256"],
            archive_size=len(archive_bytes), reader=reader_source,
            current_equal=result["current_reader"]["equal_to_tagged_notice"],
            v011_equal=result["v011_reader"]["equal_to_tagged_notice"])
        return len(files)

    def fetch_v011(self):
        remote, ref = V011_SOURCE
        subprocess.run(["git", "-C", str(self.repo), "fetch", "--no-tags", "--depth=1", remote,
                        f"+{ref}:refs/evidence/v0.1.1"], check=True, capture_output=True, timeout=120,
                       env={"PATH": os.environ.get("PATH", "/usr/bin:/bin"), "HOME": os.devnull,
                            "GIT_TERMINAL_PROMPT": "0", "GIT_CONFIG_NOSYSTEM": "1", "GIT_CONFIG_GLOBAL": os.devnull})
        if git_text(self.repo, "rev-parse", f"refs/evidence/v0.1.1^{{commit}}:{READER_PATH}") != V011_READER_BLOB:
            raise Stop("the public v0.1.1 tag carries a different reader")
        return git_bytes(self.repo, "cat-file", "blob", V011_READER_BLOB)

    # S7
    def write_report(self):
        self.report.update(substitutions=[
            "exact_ci returns this run's own id and attempt (one call)",
            "candidate from the product commit; verify_live, release_native.main and release_trial raise if reached"],
            does_not_prove=[
                "a release: no tag event, no exact-main-CI lookup, no verify_live, no signature",
                "the signed manifest path of either reader", "reproducibility of the build",
                "licence compliance or notice completeness"],
            failures=self.failures, findings=self.findings, steps_expected=list(self.expected),
            steps_ran=self.ran + ["report"], complete=True)
        data = (json.dumps(self.report, sort_keys=True, separators=(",", ":")) + "\n").encode()
        if len(data) > REPORT_LIMIT:
            raise Stop("the report exceeds its size bound")
        target = Path(self.args.report)
        target.parent.mkdir(parents=True, exist_ok=True)
        with target.open("xb") as stream:
            stream.write(data)
        say("report", sha256=hexdigest(data), size=len(data))
        return len(data)

    def run(self):
        for name in self.expected:
            self.step(name, self.write_report if name == "report" else getattr(self, name))


def final_line(expected, ran, failures, findings):
    result = "pass" if list(ran) == list(expected) and not failures else "fail"
    print(f"evidence steps ran={','.join(ran)} expected={','.join(expected)} result={result} "
          f"failures={len(failures)} findings={len(findings)}", flush=True)
    return result


def record_failure(run, error):
    """Our own Stop and Unexpected texts are fixed; a production exception gives its step, its class and a
    message only if the message is a literal sentence of the production modules."""
    step = next((name for name in run.expected if name not in run.ran), "?")
    if isinstance(error, Unexpected):
        run.failures.append(f"guarded function reached: {error}")
    elif isinstance(error, Stop):
        run.failures.append(f"check failed in step {step}: {error}")
    else:
        sentence = known_sentence(error)
        run.failures.append(f"step {step} failed: {type(error).__name__}"
                            + (f": {sentence}" if sentence else " (message not printed)"))


def finish(run):
    for failure in run.failures:
        print("evidence failure", failure, flush=True)
    for finding in run.findings:
        print("evidence finding", finding, flush=True)
    return final_line(run.expected, run.ran, run.failures, run.findings)


def main(argv=None):
    cli = argparse.ArgumentParser(description=__doc__.split("\n\n")[0])
    cli.add_argument("--repo", required=True)
    cli.add_argument("--platform", required=True, choices=sorted(MACHINES))
    cli.add_argument("--builder", required=True)
    cli.add_argument("--product-tree", required=True)
    cli.add_argument("--version", required=True)
    cli.add_argument("--work", required=True)
    cli.add_argument("--report", required=True)
    args = cli.parse_args(argv)
    os.umask(0o077)
    Path(args.work).mkdir(mode=0o700)
    load_production(args.repo)
    run = Run(args)
    try:
        run.run()
    except (Unexpected, Exception) as error:
        record_failure(run, error)
    return 0 if finish(run) == "pass" else 1


if __name__ == "__main__":
    sys.exit(main())
