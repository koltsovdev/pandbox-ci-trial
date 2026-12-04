"""Reproduce the failed hosted smoke with immutable artifacts from the production run."""
from contextlib import contextmanager
from dataclasses import asdict
from hashlib import sha256
from io import BytesIO
import json
import os
from pathlib import Path
import re
import subprocess
import sys
from tempfile import TemporaryDirectory
from types import SimpleNamespace
from unittest.mock import patch
from urllib.parse import parse_qs, urlsplit
from zipfile import ZipFile

sys.path.insert(0, str(Path.cwd() / "production/.github/release"))
import release_acceptance
import release_host
import release_receipts
from release_bundle import read_signed
from release_draft import read_proof
from release_github import GitHubDrafts
from release_registry import verify_promoted
from release_tag import ReleaseTag

TAG = ReleaseTag("koltsovdev/pandbox", 1478543302, 47229267829, 1, "v0.1.1",
                 "2e962927ef9075cf463aa783784e923c4cfdec88", "30a629704eba8dc168a9f3888031c355d0a0d685",
                 "59b37cf9ad31b3ff8ad1e819129f530998392173",
                 "22fc6259d5f2555ef1a618220f5d487c05114e69e9e39e9d2c8ec2caede64c1c")
DRAFT = 468517814
FILES = {
    "release-signed-1": (829685727, 2261304, "44766f449c06bb272491e97f20b1e4eee6a739c0399a58f3e0a249d0343cdaf6"),
    "release-promoted-1": (829685726, 1095, "b74c10984e734f7e18ab4d382077986f779d4d26ba21cf5207819b1d3479e2d5"),
}
SIGNED_RECEIPT = "b9720c76aa165a82666e8c8374fcfc4a0c75e939486a24be1f706f5226fc80db"
PROOF_RECEIPT = "dd83f6fc560779d053915ea9a21317a0460896dde978928cc25ac9f76f13db10"
CANONICAL = "unix:///var/run/docker.sock"


def stage(root, trial_token):
    client = GitHubDrafts(trial_token, "koltsovdev/pandbox-ci-trial")
    draft = client._json(f"/releases/{DRAFT}")
    if draft["draft"] is not True or draft["tag_name"] != "trial-1973-smoke-inputs-47229267829":
        raise ValueError("diagnostic inputs are not in the exact non-public draft")
    assets = {item["id"]: item for item in draft["assets"]}
    if set(assets) != {item[0] for item in FILES.values()}:
        raise ValueError("diagnostic draft inventory differs")
    for name, (identifier, size, digest) in FILES.items():
        meta = assets[identifier]
        if (meta["name"], meta["size"], meta["digest"]) != (name + ".zip", size, "sha256:" + digest):
            raise ValueError("diagnostic asset metadata differs")
        data = client.read_asset(identifier, size)
        if len(data) != size or sha256(data).hexdigest() != digest:
            raise ValueError("diagnostic artifact hash differs")
        dest = root / name
        dest.mkdir(mode=0o700)
        with ZipFile(BytesIO(data)) as artifact:
            for item in artifact.infolist():
                if not re.fullmatch(r"[a-z0-9][a-z0-9.-]+", item.filename) or item.file_size > 4*1024*1024:
                    raise ValueError("unsafe diagnostic ZIP member")
                with (dest / item.filename).open("xb") as stream:
                    stream.write(artifact.read(item))
        print(f"Verified {name} ZIP sha256:{digest}", flush=True)


def safe_install_status(work):
    path = work / "state/install-status.json"
    if not path.is_file() or path.stat().st_size > 16*1024:
        print("Installer status absent", flush=True)
        return
    value = json.loads(path.read_bytes())
    for key in ("status", "stage", "reason_code"):
        item = value.get(key)
        if isinstance(item, str) and re.fullmatch(r"[a-z_]{1,64}", item):
            print(f"Installer {key}={item}", flush=True)
    if value.get("message") in ("managed dependencies did not become healthy", "required tool warmup failed",
                                "tool builder is not ready", "Default profile was not confirmed Ready",
                                "the tool worker cannot reach the private Manager confirmation socket"):
        print(value["message"], flush=True)


def safe_worker_diagnostics(stderr):
    codes = set()
    for raw in stderr[-512 * 1024:].splitlines():
        if b"{" not in raw:
            continue
        try:
            value = json.loads(raw[raw.index(b"{"):])
        except (ValueError, RecursionError):
            continue
        if not isinstance(value, dict):
            continue
        event = value.get("event", "")
        if event in ("catalog_attempt_result", "catalog_failure_published"):
            component = value.get("component_id")
            code = value.get("error_code")
            if component in ("codex", "claude", "gitlab-cli", "github-cli") and isinstance(code, str):
                if re.fullmatch(r"[a-z_]{1,64}", code):
                    status = value.get("http_status")
                    status = status if type(status) is int and 100 <= status <= 599 else "-"
                    print(f"Catalog {component} error_code={code} http_status={status}", flush=True)
        if event in ("artifact_attempt_failed", "environment_profile_artifact_attempt_failed",
                     "environment_profile_preparation_failed",
                     "artifact_claim", "materializer_check_failed"):
            fields = (event, value.get("stage", ""), value.get("reason_code", value.get("error_code", "")),
                      value.get("mise_stage", ""), value.get("mise_failure_kind", ""), value.get("mise_lock_issue", ""))
            if all(isinstance(item, str) and re.fullmatch(r"[a-z_]{0,64}", item) for item in fields):
                codes.add(fields)
            error = value.get("error")
            if isinstance(error, str):
                clues = {
                    "no verified GitHub CLI archive was recorded for the target platform":
                        "github_cli_platform_archive_unverified",
                    "mise output exceeded its limit": "mise_output_limit",
                    "API rate limit exceeded": "github_api_rate_limit_exceeded",
                }
                for phrase, label in clues.items():
                    if phrase in error:
                        print("Mise lock evidence:", label, flush=True)
        failure = value.get("last_failure")
        if isinstance(failure, dict) and re.fullmatch(r"[a-z_]{1,64}", str(failure.get("code", ""))):
            codes.add(("worker_last_failure", "", failure["code"], "", "", ""))
    for event, stage, reason, mise_stage, mise_kind, lock_issue in sorted(codes):
        print(f"Worker event={event} stage={stage} reason_code={reason} mise_stage={mise_stage}"
              f" mise_kind={mise_kind} lock_issue={lock_issue}", flush=True)
    for clue in (b"default environment preparation failed", b"no space left on device", b"context deadline exceeded",
                 b"operation not permitted", b"cgroup", b"dial tcp", b"manifest unknown",
                 b"authorization required", b"buildx", b"duration exceeded"):
        if clue in stderr.lower():
            print("Installer stderr contains fixed clue:", clue.decode(), flush=True)


def canonical_id(engine):
    env = dict(engine.environment)
    env.pop("DOCKER_CONTEXT", None)
    observed = subprocess.run(["docker", "--host", CANONICAL, "info", "--format", "{{.ID}}"], env=env,
                              capture_output=True, text=True, check=False, timeout=8)
    return observed.stdout.strip() if observed.returncode == 0 else None


def github_rate_limit(scope, command=(), env=None):
    try:
        result = subprocess.run(
            [*command, "curl", "--disable", "--noproxy", "*", "--max-time", "10", "--silent",
             "--write-out", "\n%{http_code}", "https://api.github.com/rate_limit"],
            env=env, capture_output=True, timeout=15, check=True,
        )
        body, raw_status = result.stdout.rsplit(b"\n", 1)
        core = json.loads(body)["resources"]["core"]
        status = int(raw_status)
        values = {key: core[key] for key in ("limit", "remaining", "reset")}
        if not all(type(value) is int and value >= 0 for value in values.values()):
            raise ValueError("unexpected rate-limit response")
        print(f"GitHub anonymous core ({scope}) HTTP {status}: {values}", flush=True)
    except Exception as error:
        print(f"GitHub anonymous core ({scope}) unavailable: {type(error).__name__}", flush=True)


def default_preparation(engine):
    query = """
const d = db.getSiblingDB("pandbox");
const profile = d.environment_profiles.findOne({_id:"default"}, {status:1,desired:1,ready:1,work:1,failure:1});
const ids = ["codex","claude","gitlab-cli","github-cli"];
const slot = profile?.desired || profile?.ready || {};
print(JSON.stringify({
  status:profile?.status,
  work:{stage:profile?.work?.stage, code:profile?.work?.reason_code},
  unresolved:ids.find(id=>profile?.failure==="Versions could not be resolved for "+id),
  frozen:(slot.tools||[]).map(({id,version})=>({id,version})),
  latest:d.tool_catalogs.find({"key.component_id":{$in:ids}},{key:1,latest:1,refresh:1}).limit(12).toArray()
    .map(c=>({id:c.key.component_id,version:c.latest?.release?.version,phase:c.refresh?.phase,
       code:c.refresh?.failure?.code,stage:c.refresh?.failure?.stage,http:c.refresh?.failure?.http_status})),
  artifacts:d.tool_artifacts.find({$or:[{tool:{$in:ids}}, {_id:slot.workspace_build_key}]},
    {tool:1,version:1,stage:1,status:1,"last_failure.stage":1,"last_failure.code":1})
    .sort({updated_at:-1}).limit(12).toArray()
}));
"""
    try:
        container, _ = release_acceptance.mongo(engine)
        data = json.loads(release_acceptance.mongo_command(engine, container, query))
    except Exception as error:
        print(f"Default preparation readback unavailable: {type(error).__name__}", flush=True)
        return
    identifier = r"[a-z][a-z0-9_-]{0,63}"
    version = r"[0-9]+\.[0-9]+\.[0-9]+(?:[-+][a-zA-Z0-9.-]{1,32})?"

    def safe(item, pattern, default="-"):
        return item if isinstance(item, str) and re.fullmatch(pattern, item) else default

    print(f"Default profile status {safe(data.get('status'), identifier)}", flush=True)
    print("Default work", safe(data["work"].get("stage"), identifier), safe(data["work"].get("code"), identifier),
          "unresolved component", safe(data.get("unresolved"), identifier), flush=True)
    for item in data["frozen"]:
        print("Default frozen", safe(item.get("id"), identifier), safe(item.get("version"), version), flush=True)
    for item in data["latest"]:
        http = item.get("http")
        http = http if type(http) is int and 100 <= http <= 599 else "-"
        print("Default latest", safe(item.get("id"), identifier), safe(item.get("version"), version),
              "phase", safe(item.get("phase"), identifier), "failure", safe(item.get("stage"), identifier),
              safe(item.get("code"), identifier), "http", http, flush=True)
    for item in data["artifacts"]:
        failure = item.get("last_failure") or {}
        print("Artifact", safe(item.get("tool"), identifier, "workspace"), safe(item.get("version"), version),
              "status", safe(item.get("status"), identifier), "stage", safe(item.get("stage"), identifier),
              "failure", safe(failure.get("stage"), identifier), safe(failure.get("code"), identifier), flush=True)
    try:
        worker = release_acceptance.running_image(engine, "tool-worker")["Id"]
        github_rate_limit("worker after install", ["docker", "--context", release_host.CONTEXT, "exec", worker],
                          engine.environment)
        command = ["docker", "--context", release_host.CONTEXT, "logs", "--tail", "150", worker]
        logs = release_host.run(command, env=engine.environment, timeout=10, success=False)
        safe_worker_diagnostics(logs.stdout + logs.stderr)
    except Exception as error:
        print(f"Worker diagnostics unavailable: {type(error).__name__}", flush=True)


def exercise(signed, platform, mode):
    run_original = release_host.run
    popen_original = subprocess.Popen
    host_original = release_host.host_engine

    def run(command, **kwargs):
        result = run_original(command, **kwargs)
        if command[:2] == ["python3", "-I"]:
            print(f"Exact installer return code {result.returncode}", flush=True)
            if result.returncode:
                safe_worker_diagnostics(result.stderr)
        return result

    def popen(command, *args, **kwargs):
        if mode == "canonical" and command[0] == "dockerd":
            command = [*command, "--host", CANONICAL]
        return popen_original(command, *args, **kwargs)

    @contextmanager
    def host(target):
        with host_original(target) as (engine, engine_id, work):
            same = canonical_id(engine) == engine_id
            print(f"Compose socket reaches isolated Engine: {same}", flush=True)
            if same != (mode == "canonical"):
                raise ValueError("unexpected Compose socket identity")
            try:
                yield engine, engine_id, work
            except Exception:
                safe_install_status(work)
                default_preparation(engine)
                raise
            else:
                default_preparation(engine)

    try:
        with (patch.object(release_host, "run", run), patch.object(release_host.subprocess, "Popen", popen),
              patch.object(release_acceptance, "host_engine", host)):
            result = release_acceptance.smoke(signed, platform)
    except Exception as error:
        # Only fixed source messages or HTTP statuses enter the public trial log.
        safe = re.fullmatch(r"(?:public installer returned an unexpected status|release acceptance [a-z ]+"
                            r"|running Manager identity differs from the deployment receipt"
                            r"|installed release differs from the verified signed candidate"
                            r"|HTTP Error [0-9]{3}: [A-Za-z ]+)", str(error))
        print(f"Smoke exception {type(error).__name__}: {safe.group() if safe else 'details withheld'}", flush=True)
        if mode == "original":
            raise SystemExit(1)
        raise SystemExit(2)
    print(f"Exact clean smoke passed {result['platform']}", flush=True)


def main():
    assert os.environ["GITHUB_REPOSITORY_ID"] == "1479775932"
    token = os.environ.pop("GITHUB_TOKEN")
    github_rate_limit("host before install")
    with TemporaryDirectory(prefix="pandbox-smoke-inputs-") as temp:
        root = Path(temp)
        if os.environ["CANDIDATE_VERSION"] == "v0.1.0":
            assets, _ = release_acceptance.archived_baseline(root)
            signed = SimpleNamespace(tag=SimpleNamespace(version="v0.1.0"), assets=assets, read=assets.__getitem__)
            print("Verified four pinned published v0.1.0 ARM64 assets", flush=True)
            exercise(signed, os.environ["PLATFORM"], os.environ["MODE"])
            return
        assert os.environ["CANDIDATE_VERSION"] == TAG.version
        stage(root, token)
        # The trial token cannot list production artifacts. Use the authenticated metadata
        # captured when the exact hash-pinned ZIPs were copied into the trial draft.
        with patch.object(release_receipts, "github_json", recorded_artifact_metadata):
            signed = read_signed(root / "release-signed-1", TAG, SIGNED_RECEIPT)
            promoted, metadata = read_proof(root, TAG, signed, "promoted")
        if metadata["proof_sha256"] != PROOF_RECEIPT or signed.receipt["release"] != asdict(TAG):
            raise ValueError("unexpected proof or signed attempt")
        verify_promoted(TAG, signed, promoted)
        print(f"Verified signed release and anonymous promotion for run {TAG.run_id}/{TAG.run_attempt}", flush=True)
        exercise(signed, os.environ["PLATFORM"], os.environ["MODE"])


def recorded_artifact_metadata(path, _token, **_options):
    target = urlsplit(path)
    if target.path != f"/repos/{TAG.repository}/actions/runs/{TAG.run_id}/artifacts":
        raise ValueError("unexpected artifact metadata path")
    name, = parse_qs(target.query)["name"]
    kind = {"release-signed-1": "signed", "release-promoted-1": "promoted"}[name]
    record = Path(__file__).with_name("trial-smoke-evidence") / (kind + ".json")
    return {"artifacts": [json.loads(record.read_bytes())], "total_count": 1}


if __name__ == "__main__":
    try:
        main()
    except Exception as error:
        sys.exit(f"Diagnostic stopped before smoke: {type(error).__name__}")
