"""Bind one protected tag push to its public source and Actions attempt."""

from dataclasses import asdict, dataclass
import hashlib
import json
import os
from pathlib import Path
import re
import subprocess
import sys


PUBLIC_ROOT = "0980f33c557973006fd58573bbb4ef5f0bac5312"
REPOSITORIES = {"koltsovdev/pandbox": 1478543302, "koltsovdev/pandbox-ci-trial": 1479775932}
WORKFLOW = ".github/workflows/release.yml"
OID = re.compile(r"[0-9a-f]{40}")
NUMBER = re.compile(r"[1-9][0-9]{0,19}")
VERSION = re.compile(r"v(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})")


def git(repo, *args):
    env = {key: value for key, value in os.environ.items() if not key.startswith("GIT_")}
    env.update(GIT_CONFIG_NOSYSTEM="1", GIT_CONFIG_GLOBAL=os.devnull, GIT_TERMINAL_PROMPT="0")
    try:
        return subprocess.check_output(
            ["git", "--no-replace-objects", "-c", f"safe.directory={Path(repo).resolve()}", "-C", str(repo), *args],
            env=env, stderr=subprocess.DEVNULL, timeout=60,
        )
    except (subprocess.CalledProcessError, subprocess.TimeoutExpired):
        raise ValueError("could not verify the release Git objects") from None


def revision(repo, ref):
    oid = git(repo, "rev-parse", "--verify", ref).decode("ascii").strip()
    if not OID.fullmatch(oid):
        raise ValueError("invalid release Git object")
    return oid


def number(env, key):
    value = env.get(key, "")
    if not NUMBER.fullmatch(value):
        raise ValueError("missing Actions attempt identity")
    return int(value)


@dataclass(frozen=True)
class ReleaseTag:
    repository: str
    repository_id: int
    run_id: int
    run_attempt: int
    version: str
    tag_object: str
    source: str
    tree: str
    workflow_sha256: str

    @property
    def ref(self):
        return "refs/tags/" + self.version

    @property
    def rehearsal(self):
        return self.repository == "koltsovdev/pandbox-ci-trial"

    def verify_live(self, repo):
        remote = f"https://github.com/{self.repository}.git"
        expected = f"{self.tag_object}\t{self.ref}\n".encode("ascii")
        if git(repo, "ls-remote", "--refs", remote, self.ref) != expected:
            raise ValueError("live release tag differs from the event")
        git(repo, "fetch", "--no-tags", "--no-write-fetch-head", remote,
            "+refs/heads/main:refs/remotes/release-origin/main")
        git(repo, "merge-base", "--is-ancestor", self.source, "refs/remotes/release-origin/main")


def read_tag(repo, env, root=PUBLIC_ROOT):
    repository = env.get("GITHUB_REPOSITORY", "")
    repository_id = number(env, "GITHUB_REPOSITORY_ID")
    if (REPOSITORIES.get(repository) != repository_id
            or env.get("GITHUB_EVENT_NAME") != "push" or env.get("GITHUB_REF_TYPE") != "tag"
            or env.get("GITHUB_REF_PROTECTED") != "true"):
        raise ValueError("release requires a protected tag push in the allowed repository")
    ref = env.get("GITHUB_REF", "")
    version = ref.removeprefix("refs/tags/")
    match = VERSION.fullmatch(version)
    if ref != f"refs/tags/{version}" or not match or tuple(map(int, match.groups())) < (0, 1, 1):
        raise ValueError("release requires a version tag from v0.1.1")
    if git(repo, "rev-parse", "--is-shallow-repository").strip() != b"false":
        raise ValueError("release checkout requires full public history")
    tag_object = revision(repo, ref)
    source = revision(repo, ref + "^{commit}")
    header = git(repo, "cat-file", "tag", tag_object).split(b"\n\n", 1)[0].splitlines()
    identities = (tag_object, source)
    if (header[:3] != [f"object {source}".encode(), b"type commit", f"tag {version}".encode()]
            or revision(repo, "HEAD") != source or env.get("GITHUB_SHA") not in identities
            or env.get("GITHUB_WORKFLOW_SHA") not in identities
            or env.get("GITHUB_WORKFLOW_REF") != f"{repository}/{WORKFLOW}@{ref}"):
        raise ValueError("release checkout, annotated tag and workflow must match")
    event_path = Path(env.get("GITHUB_EVENT_PATH", ""))
    with event_path.open("rb") as stream:
        event_bytes = stream.read(4 * 1024 * 1024 + 1)
    if len(event_bytes) > 4 * 1024 * 1024:
        raise ValueError("release event is too large")
    event = json.loads(event_bytes)
    if (not isinstance(event, dict) or event.get("ref") != ref or event.get("created") is not True
            or event.get("deleted") is not False
            or event.get("forced") is not False or event.get("before") != "0" * 40
            or event.get("after") not in identities):
        raise ValueError("release event must be the creation of the annotated tag")

    roots = git(repo, "rev-list", "--max-parents=0", source).decode("ascii").splitlines()
    if roots != [root] or source == root:
        raise ValueError("release tag must descend from the published source root")
    git(repo, "merge-base", "--is-ancestor", source, "refs/remotes/origin/main")
    return ReleaseTag(
        repository, repository_id, number(env, "GITHUB_RUN_ID"), number(env, "GITHUB_RUN_ATTEMPT"),
        version, tag_object, source, revision(repo, source + "^{tree}"),
        hashlib.sha256(git(repo, "show", f"{source}:{WORKFLOW}")).hexdigest(),
    )


def main():
    repo = Path.cwd()
    try:
        tag = read_tag(repo, os.environ)
        tag.verify_live(repo)
        print(json.dumps(asdict(tag), sort_keys=True))
    except (OSError, ValueError, TypeError):
        sys.exit("Release tag verification failed.")


if __name__ == "__main__":
    main()
