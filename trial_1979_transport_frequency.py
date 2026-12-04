"""Read-only hosted archive transfer diagnostics in the exact Worker network."""

import ipaddress
import json
import os
from pathlib import Path
import re
import subprocess
import sys
from urllib.parse import urlsplit

ROOT = Path(__file__).resolve().parent
sys.path.insert(0, str(ROOT / "candidate/.github/release"))
from release_host import CONTEXT, QUOTA_IMAGE, host_engine, route_assets

WORKERS = {
    "linux/arm64": (
        "47a6b3007e4c5a44b7a45ccd318d0020f827340865e8ae9309ce4efdd9e5a5b9",
        "8ec6b648184928d8d48a43af445d2a781897cf4c4d508442b4ddd3392abb11c9", "linux-arm64", "arm64",
    ),
    "linux/amd64": (
        "5e4707e201510d203e7468e782f83d63f0959dea4a3d951ca12ecee53e215f6f",
        "9ad8d3d9fae9769bb9b388921934cebfa1f509d9ce74d7b4c6b05ac4313a867d", "linux-x64", "amd64",
    ),
}
COMPOSITE = "e3429112f654f5826fd867c1db6eecabd6c4cd2e"


def curl_command(engine, worker, url):
    return subprocess.Popen(["docker", "--context", CONTEXT, "run", "--rm", "--pull=never",
                             "--network", "container:" + worker, "--cap-drop=ALL", "--read-only",
                             "--security-opt=no-new-privileges", QUOTA_IMAGE, "--disable", "--noproxy", "*",
                             "--silent", "--show-error", "--verbose", "--location", "--output", "/dev/null", "--max-time", "45",
                             "--write-out", "%{http_code}\n%{time_total}\n%{size_download}\n%{url_effective}\n%{exitcode}\n%{num_redirects}\n",
                             url], env=engine.environment, stdin=subprocess.DEVNULL, stdout=subprocess.PIPE,
                            stderr=subprocess.PIPE, text=True)


def observation(engine, worker, target, checksum, archive, profile):
    probe = subprocess.Popen(["docker", "--context", CONTEXT, "exec", worker, "node", "-e",
                              (ROOT / "trial_1979_mise_measure.cjs").read_text(), target, checksum, archive, profile],
                             env=engine.environment, stdin=subprocess.DEVNULL, stdout=subprocess.PIPE,
                             stderr=subprocess.PIPE, text=True)
    curl = None
    for raw in probe.stdout:
        event = json.loads(raw)
        if event["kind"] == "archive_request" and curl is None:
            curl = curl_command(engine, worker, event["url"])
        print(json.dumps(event, ensure_ascii=True), flush=True)
    if probe.wait(timeout=20) != 0:
        raise ValueError("hosted diagnostic process failed")
    if curl is not None:
        data, trace = curl.communicate(timeout=55)
        routes = []
        for match in re.findall(r"Trying (\[[0-9A-Fa-f:]+\]|[0-9.]+):443", trace):
            routes.append(str(ipaddress.ip_address(match.strip("[]"))))
        print(json.dumps({"kind": "curl_transport_debug", "attempted_ips": routes,
                          "connection_refused": "connection refused" in trace.lower()}), flush=True)
        values = data.splitlines()
        if len(values) != 6:
            raise ValueError("invalid anonymous curl diagnostic response")
        status, elapsed, size, final, code, redirects = values
        host = urlsplit(final).hostname
        if not host or not re.fullmatch(r"[A-Za-z0-9.-]+", host):
            raise ValueError("invalid response host")
        print(json.dumps({"kind": "parallel_curl", "status": int(status), "elapsed_s": float(elapsed),
                          "size_bytes": int(size), "final_host": host, "curl_exit": int(code),
                          "redirect_count": int(redirects)}), flush=True)


def main():
    assert os.environ["GITHUB_REPOSITORY"] == "koltsovdev/pandbox-ci-trial"
    assert os.environ["GITHUB_REPOSITORY_ID"] == "1479775932"
    assert os.environ["GITHUB_REF"] == "refs/heads/diag/1979-gh-transport-cause"
    assert subprocess.check_output(["git", "-C", ROOT / "candidate", "rev-parse", "HEAD"], text=True).strip() == COMPOSITE
    platform = os.environ["TRIAL_PLATFORM"]
    digest, checksum, target, suffix = WORKERS[platform]
    reference = "ghcr.io/koltsovdev/pandbox/tool-worker@sha256:" + digest
    archive = "gh_2.106.0_linux_" + suffix + ".tar.gz"
    with host_engine(platform) as (engine, _, work):
        engine.call(["pull", "--platform", platform, reference], timeout=90)
        engine.call(["pull", "--platform", platform, QUOTA_IMAGE], timeout=60)
        image = engine.inspect("image", reference)
        assert reference in image["RepoDigests"] and image["Architecture"] == suffix
        engine.call(["network", "create", "pandbox-release-lock"])
        worker = None
        try:
            with route_assets(engine, work, {}):
                worker = engine.call(["run", "--rm", "--detach", "--pull=never", "--network", "pandbox-release-lock",
                                      "--entrypoint", "/bin/sh", reference, "-c", "sleep 410"]).strip()
                assert re.fullmatch(r"[a-f0-9]{64}", worker)
                print("Same Engine and Worker with installer asset hostname mapping", flush=True)
                observation(engine, worker, target, checksum, archive, "gh-only")
            print("Same Engine and Worker after restoring the original host file", flush=True)
            observation(engine, worker, target, checksum, archive, "gh-only")
        finally:
            if worker:
                engine.call(["rm", "--force", worker], timeout=10)


if __name__ == "__main__":
    main()
