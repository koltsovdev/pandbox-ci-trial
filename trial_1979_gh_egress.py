"""Observe one anonymous GitHub CLI lock with an exact archived Worker."""

import json
import os
from pathlib import Path
import re
import subprocess
import sys
import tempfile
import tomllib
from urllib.error import HTTPError, URLError
from urllib.parse import parse_qsl, urlencode, urlsplit
from urllib.request import ProxyHandler, Request, build_opener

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
printf '[tools]\n"aqua:cli/cli" = "2.106.0"\n' >mise.toml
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


def headers_for(parsed):
    query = urlencode([(k, v) for k, v in parse_qsl(parsed.query) if k in {"page", "per_page"} and v.isdigit()])
    url = parsed._replace(query=query, fragment="").geturl()
    request = Request(url, headers={"Accept": "application/vnd.github+json", "User-Agent": "mise/2026.9.16"})
    try:
        try:
            response = build_opener(ProxyHandler({})).open(request, timeout=20)
        except HTTPError as error:
            response = error
        with response:
            def decimal(key):
                value = response.headers.get(key, "")
                return int(value) if value.isdecimal() else None
            return {"status": response.status, **{
                key: decimal(key) for key in ("X-RateLimit-Limit", "X-RateLimit-Remaining", "X-RateLimit-Reset", "Retry-After")
            }}
    except (OSError, URLError):
        return {"status": "transport_error"}


def report_trace(raw):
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
    for path, parsed in api.items():
        print(json.dumps({"source": "anonymous_header_readback", "host": parsed.netloc,
                          "path": path, **headers_for(parsed)}), flush=True)


def main():
    ref = os.environ["GITHUB_REF"]
    assert (os.environ["GITHUB_REPOSITORY"] == "koltsovdev/pandbox-ci-trial"
            and os.environ["GITHUB_REPOSITORY_ID"] == "1479775932"
            and ref == "refs/heads/diag/1979-gh-lock-egress"
            and os.environ["RUNNER_ENVIRONMENT"] == "github-hosted" and os.uname().machine == "aarch64")
    with tempfile.TemporaryDirectory() as directory:
        Path(directory, "config.json").write_text('{"auths":{}}')
        env = {"PATH": "/usr/local/bin:/usr/bin:/bin", "DOCKER_CONFIG": directory, "HOME": directory}
        result = subprocess.run(["docker", "run", "--rm", "--platform", "linux/arm64", "--entrypoint", "/bin/sh",
                                 WORKER, "-c", SCRIPT, "trial-lock", MISE], env=env, stdin=subprocess.DEVNULL,
                                capture_output=True, check=False, timeout=180)
    report_trace(result.stderr)
    raw = result.stdout.partition(b"\nPANDBOX_TRIAL_LOCK\n")[2]
    lock = tomllib.loads(raw.decode("utf-8")) if raw else {}
    candidates = lock.get("tools", {}).get(BACKEND, [])
    matching = [record for record in candidates if record.get("version") == VERSION and record.get("backend") == BACKEND]
    fields = matching[0].get("platforms.linux-arm64", {}) if matching else {}
    checksum, url = fields.get("checksum", ""), fields.get("url", "")
    verified = bool(re.fullmatch(r"sha256:[a-f0-9]{64}", checksum)
                    and re.fullmatch(r"https://github\.com/cli/cli/releases/download/v2\.106\.0/gh_2\.106\.0_linux_arm64\.tar\.gz", url))
    print(json.dumps({"mise_exit": result.returncode, "lock_written": bool(raw), "matching_entry": bool(matching),
                      "platform_table": bool(fields), "verified_fields": verified,
                      "checksum": checksum if verified else None}), flush=True)
    if not raw and b"TRIAL_LOCK" not in result.stdout:
        sys.exit("Hosted trial could not run the pinned mise binary")


if __name__ == "__main__":
    if len(sys.argv) == 2:
        report_trace(Path(sys.argv[1]).read_bytes())
    else:
        main()
