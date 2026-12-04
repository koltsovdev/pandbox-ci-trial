"""Observe one anonymous GitHub CLI lock with an exact archived Worker."""

import json
import os
from contextlib import contextmanager
from pathlib import Path
import re
import subprocess
import sys
import tempfile
import tomllib
from urllib.parse import parse_qsl, urlencode, urlsplit

WORKER = "ghcr.io/koltsovdev/pandbox/tool-worker@sha256:47a6b3007e4c5a44b7a45ccd318d0020f827340865e8ae9309ce4efdd9e5a5b9"
MISE = "8ec6b648184928d8d48a43af445d2a781897cf4c4d508442b4ddd3392abb11c9"
BACKEND = "aqua:cli/cli"
VERSION = "2.106.0"
SCRIPT = r"""
set -eu
printf '%s  /usr/local/bin/mise\n' "$1" | sha256sum -c -
dir=$(mktemp -d /tmp/pandbox-mise-command-trial-XXXXXX)
cache=$(mktemp -d /opt/pandbox/mise-cache/pandbox-mise-cache-trial-XXXXXX)
trap 'rm -rf -- "$dir" "$cache"' EXIT
cd "$dir"
umask 077
printf '%s\n' "$2" >mise.toml
printf 'PANDBOX_LOOKUP\n'
node -e 'require("node:dns").lookup("github.com", {all:true}, (_, rows) => console.log(JSON.stringify(rows || [])))'
printf 'PANDBOX_LOOKUP_END\n'
rc=0
env -i PATH=/usr/local/bin:/usr/bin:/bin HOME="$dir" \
  XDG_CONFIG_HOME="$dir/config" MISE_CONFIG_DIR="$dir/config" MISE_DATA_DIR="$dir/data" \
  MISE_CACHE_DIR="$cache" MISE_STATE_DIR="$dir/state" MISE_USE_VERSIONS_HOST=0 \
  MISE_TRUSTED_CONFIG_PATHS="$dir" MISE_ALL_COMPILE=0 MISE_NODE_COMPILE=0 MISE_LOG_LEVEL=trace MISE_DEBUG=1 \
  /usr/local/bin/mise --no-hooks lock --platform linux-arm64 || rc=$?
printf '\nPANDBOX_TRIAL_LOCK\n'
if [ -f mise.lock ]; then cat mise.lock; fi
exit "$rc"
"""
REQUEST = re.compile(r"^(?:DEBUG\s+)?(GET|HEAD|POST)\s+(https://[^\s]+)(?:\s+([1-5][0-9]{2})\b)?")
HOSTS = {"api.github.com", "github.com", "release-assets.githubusercontent.com", "objects.githubusercontent.com",
         "raw.githubusercontent.com", "ghcr.io"}


def header_reader(command, parsed):
    query = urlencode([(k, v) for k, v in parse_qsl(parsed.query) if k in {"page", "per_page"} and v.isdigit()])
    url = parsed._replace(query=query, fragment="").geturl()
    code = """
const url = process.argv[1];
fetch(url, {signal: AbortSignal.timeout(12000)}).then(async response => {
  const headers = Object.fromEntries(["x-ratelimit-limit", "x-ratelimit-remaining", "x-ratelimit-reset", "retry-after"]
    .map(key => [key, /^\d+$/.test(response.headers.get(key)) ? Number(response.headers.get(key)) : null]));
  const data = response.ok ? "" : (await response.text()).toLowerCase();
  console.log(JSON.stringify({...headers, status: response.status,
    secondary: data.includes("secondary rate limit"), abuse: data.includes("abuse detection")}));
}).catch(() => console.log(JSON.stringify({status: "transport_error"})));
"""
    return json.loads(command(["node", "-e", code, url]).stdout)


def report_trace(raw, header_read=None):
    api = {}
    for line in raw.decode("utf-8", errors="replace").splitlines():
        match = REQUEST.match(line.strip())
        if not match:
            continue
        method, url, status = match.groups()
        parsed = urlsplit(url)
        if parsed.netloc not in HOSTS or not re.fullmatch(r"/[A-Za-z0-9._/%:@+-]*", parsed.path):
            continue
        print(json.dumps({"source": "mise", "method": method, "host": parsed.netloc, "path": parsed.path,
                          "status": int(status) if status else None}), flush=True)
        if parsed.netloc == "api.github.com" and parsed.path.startswith("/repos/cli/cli/") and method == "GET":
            api[parsed.path] = parsed
    if header_read:
        for path, parsed in api.items():
            print(json.dumps({"source": "anonymous_header_readback", "host": parsed.netloc,
                              "path": path, **header_read(parsed)}), flush=True)
    clues = {
        "failed to get github release asset": "release_asset_lookup",
        "github attestation api query failed": "attestation_api",
        "lock-time provenance verification failed": "provenance_verification",
        "connection refused": "connection_refused",
        "certificate verify failed": "certificate_verify_failed",
        "secondary rate limit": "secondary_rate_limit",
        "rate limit exceeded": "rate_limit_exceeded",
        "aqua lock resolution failed": "aqua_resolution_failed",
    }
    text = raw.decode("utf-8", errors="replace").lower()
    for clue, code in clues.items():
        if clue in text:
            print(json.dumps({"source": "mise", "error_kind": code}), flush=True)



@contextmanager
def installer_alias():
    path = Path("/etc/hosts")
    original = path.read_bytes()
    try:
        path.write_bytes(b"127.0.0.1 github.com\n" + original)
        yield
    finally:
        path.write_bytes(original)


def inspect_lock(result, version, label, header_read):
    print("Fresh lock probe", label, version, flush=True)
    lookup = result.stdout.partition(b"PANDBOX_LOOKUP\n")[2].partition(b"PANDBOX_LOOKUP_END\n")[0]
    if lookup:
        rows = json.loads(lookup)
        print(json.dumps({"github_resolves_to_loopback": any(row["address"] in {"127.0.0.1", "::1"} for row in rows)}),
              flush=True)
    report_trace(result.stderr, header_read)
    raw = result.stdout.partition(b"\nPANDBOX_TRIAL_LOCK\n")[2]
    lock = tomllib.loads(raw.decode("utf-8")) if raw else {}
    candidates = lock.get("tools", {}).get(BACKEND, [])
    matching = [record for record in candidates if record.get("version") == version and record.get("backend") == BACKEND]
    fields = matching[0].get("platforms.linux-arm64", {}) if matching else {}
    checksum, url = fields.get("checksum", ""), fields.get("url", "")
    verified = bool(re.fullmatch(r"sha256:[a-f0-9]{64}", checksum) and
                    url == f"https://github.com/cli/cli/releases/download/v{version}/gh_{version}_linux_arm64.tar.gz")
    print(json.dumps({"mise_exit": result.returncode, "lock_written": bool(raw), "matching_entry": bool(matching),
                      "platform_table": bool(fields), "url_present": bool(url), "sha256_present": bool(checksum),
                      "verified_fields": verified, "checksum": checksum if verified else None}), flush=True)
    if not raw and b"TRIAL_LOCK" not in result.stdout:
        sys.exit("Hosted trial could not run the pinned mise binary")


def main():
    ref = os.environ["GITHUB_REF"]
    assert (os.environ["GITHUB_REPOSITORY"] == "koltsovdev/pandbox-ci-trial"
            and os.environ["GITHUB_REPOSITORY_ID"] == "1479775932"
            and ref == "refs/heads/diag/1979-gh-lock-egress"
            and os.environ["RUNNER_ENVIRONMENT"] == "github-hosted" and os.uname().machine == "aarch64")
    with tempfile.TemporaryDirectory() as directory:
        Path(directory, "config.json").write_text('{"auths":{}}')
        env = {"PATH": "/usr/local/bin:/usr/bin:/bin", "DOCKER_CONFIG": directory, "HOME": directory}

        def docker(args, *, checked=True, timeout=45):
            return subprocess.run(["docker", *args], env=env, stdin=subprocess.DEVNULL,
                                  capture_output=True, check=checked, timeout=timeout)

        network = "trial-1979-standalone"
        docker(["network", "create", network])
        identity = docker(["run", "--detach", "--rm", "--platform", "linux/arm64", "--network", network,
                           "--entrypoint", "/bin/sh", WORKER, "-c", "sleep 360"], timeout=75).stdout.decode().strip()
        assert re.fullmatch(r"[0-9a-f]{64}", identity)
        try:
            command = lambda args: docker(["exec", identity, *args])
            header_read = lambda parsed: header_reader(command, parsed)

            def probe(label, version, *, four=False):
                config = f'[tools]\n"aqua:cli/cli" = "{version}"\n'
                if four:
                    config += ('"npm:@anthropic-ai/claude-code" = "2.1.335"\n'
                               '"npm:@openai/codex" = "0.173.0"\n'
                               '"gitlab:gitlab-org/cli" = "1.134.0"\n')
                result = docker(["exec", identity, "/bin/sh", "-c", SCRIPT, "trial-lock", MISE, config],
                                checked=False, timeout=75)
                inspect_lock(result, version, label, header_read)

            probe("standalone", "2.106.0")
            probe("standalone", "2.106.1")
            probe("four-tool", "2.106.0", four=True)
            with installer_alias():
                probe("standalone-with-installer-host-alias", "2.106.0")
        finally:
            docker(["rm", "--force", identity], checked=False)
            docker(["network", "rm", network], checked=False)


if __name__ == "__main__":
    if len(sys.argv) == 2:
        report_trace(Path(sys.argv[1]).read_bytes())
    else:
        main()
