"""Check the protected main CI result before using a release tag."""

import json
import os
from urllib.parse import urlencode
from urllib.request import HTTPRedirectHandler, Request, build_opener


class NoRedirect(HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None


def github_json(path, token, *, timeout=30):
    headers = {"Accept": "application/vnd.github+json", "X-GitHub-Api-Version": "2022-11-28"}
    if token:
        headers["Authorization"] = f"Bearer {token}"
    url = "https://api.github.com" + path
    with build_opener(NoRedirect()).open(Request(url, headers=headers), timeout=timeout) as response:
        data = response.read(4 * 1024 * 1024 + 1)
    if len(data) > 4 * 1024 * 1024:
        raise ValueError("GitHub response exceeded its release proof budget")
    return json.loads(data)


def exact_ci(tag):
    query = urlencode(dict(branch="main", event="push", head_sha=tag.source, status="success", per_page=20))
    document = github_json(
        f"/repos/{tag.repository}/actions/workflows/ci.yml/runs?{query}",
        os.environ.get("GITHUB_TOKEN"),
    )
    for run in document["workflow_runs"]:
        if (run.get("repository", {}).get("id") == tag.repository_id
                and (run.get("head_repository") or {}).get("id") == tag.repository_id
                and run.get("head_sha") == tag.source and run.get("head_branch") == "main"
                and run.get("path") == ".github/workflows/ci.yml"
                and run.get("event") == "push" and run.get("status") == "completed"
                and run.get("conclusion") == "success"
                and type(run.get("id")) is int and run["id"] > 0
                and type(run.get("run_attempt")) is int and run["run_attempt"] > 0):
            return {"run_id": run["id"], "run_attempt": run["run_attempt"]}
    raise ValueError("the tagged commit needs a successful CI push run on main")
