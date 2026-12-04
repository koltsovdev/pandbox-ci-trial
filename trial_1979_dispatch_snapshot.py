"""Read a bounded Default replay sample from the disposable Mongo."""

import json
import re
import subprocess

from release_host import CONTEXT, PROJECT, run


REPLAY = """
const crypto = require("node:crypto");
const d = db.getSiblingDB("pandbox");
const workerID = "tool-worker";
const ids = ["claude", "codex", "github-cli", "gitlab-cli"];
const keys = ids.map(id => ({
  _id: "component:" + crypto.createHash("sha256").update(JSON.stringify(["tools",id,"mise-v1","linux/arm64"])).digest("hex"),
  kind:"tools", component_id:id, source:"mise-v1", platform:"linux/arm64"
}));
const profiles = d.getCollection("environment_profiles");
const artifacts = d.getCollection("tool_artifacts");
const worker = d.getCollection("tool_worker_state");
const fields = {
  _id:1,kind:1,environment:1,generation:1,status:1,stage:1,lease_expires_at:1,claimant:1,attempt:1,
  eviction:1,cleanup_pending:1,local_image:1,image:1,verification_revision:1,verification_requested:1,
  verification_attempts:1,verification_next_attempt_at:1,evidence:1,platform:1,base_image:1,
  build_input_digest:1,recipe_revision:1,source_identity:1,integrity:1,tool:1,version:1
};
function snap(now) {
  const state = worker.findOne({_id:workerID}, {preparation_revision:1, preparation_slots:1,
    requested_revision:1,completed_revision:1,target_build_keys:1});
  const raw = profiles.findOne({_id:"default"});
  const profile = {};
  let frozen_input_sha256 = null, frozen_input_size = 0;
  if (raw) {
    const fixed = ["_id","active","revision","state_revision","definition","pending_definition","desired",
      "ready","published_definition","owner_id","status","work"];
    for (const field of Object.keys(raw)) {
      if (fixed.includes(field) || field.startsWith("retry_")) profile[field] = raw[field];
    }
    if (raw.frozen_input) {
      const bytes = Buffer.from(raw.frozen_input.value());
      frozen_input_size = bytes.length;
      frozen_input_sha256 = crypto.createHash("sha256").update(bytes).digest("hex");
    }
  }
  const catalogs = d.getCollection("tool_catalogs").find({_id:{$in:keys.map(k => k._id)}},
    {_id:1,key:1,latest:1,revision:1,releases:1,refresh:1,failed_targets:1}).sort({_id:1}).toArray();
  const desired = profile.desired?.workspace_build_key;
  const slots = (state?.preparation_slots ?? []).filter(s => s.kind === "build" && s.build_key).map(s => s.build_key);
  const filter = {$or:[
    {_id:desired ?? ""}, {status:"building"},
    {_id:{$in:slots}, "attempt.dispatched":true, $or:[{status:"queued"},{status:"failed",cleanup_pending:true}]}
  ]};
  const claims = profiles.find({active:true,"work.phase":"running","work.lease_until":{$gt:now},"work.deadline":{$gt:now}},
    {_id:1,work:1}).sort({_id:1}).limit(65).toArray();
  return {profile,catalogs,state,claims,artifacts:artifacts.find(filter,fields).sort({_id:1}).limit(65).toArray(),
    frozen_input_sha256,frozen_input_size};
}
// The stock fixture Mongo is standalone. Fence across collections by requiring
// identical canonical BSON projections in two consecutive complete reads.
const at = new Date();
let left = EJSON.stringify(snap(at), {relaxed:false}), right = "";
let matched = false, reads = 1, observed_at = at;
for (; reads < 7; ) {
  observed_at = new Date();
  right = EJSON.stringify(snap(at), {relaxed:false});
  ++reads;
  if (right === left) { matched = true; break; }
  left = right;
}
print("PANDBOX_REPLAY " + JSON.stringify({at,observed_at,reads,matched,keys,snapshot:JSON.parse(right)}));
"""


def replay_fields(value):
    if isinstance(value, list):
        return [replay_fields(item) for item in value]
    if not isinstance(value, dict):
        if isinstance(value, str) and ("://" in value or value.startswith("/")):
            # Keep only stock public registry asset URLs without embedded auth or query strings.
            if not re.fullmatch(r"https://(?:registry\.npmjs\.org|github\.com|api\.github\.com|gitlab\.com)/[\w./%+-]+", value):
                return "<redacted>"
        return value
    result = {}
    for key, item in value.items():
        if key in ("reason", "message", "diagnostic", "next", "visited", "stderr", "stdout"):
            if key not in ("reason", "message") or not isinstance(item, str) or not re.fullmatch(r"[a-z0-9_-]{1,64}", item):
                result[key] = None
                continue
        if key == "evidence" and isinstance(item, str):
            result[key] = json.dumps(replay_fields(json.loads(item)), separators=(",", ":"))
        else:
            result[key] = replay_fields(item)
    return result


def capture_replay(engine):
    try:
        def owned(service):
            value = engine.call(["ps", "--no-trunc", "--filter", f"label=com.docker.compose.project={PROJECT}",
                                 "--filter", f"label=com.docker.compose.service={service}", "--format", "{{.ID}}"],
                                timeout=3).strip()
            if not re.fullmatch(r"[a-f0-9]{64}", value):
                raise ValueError("trial component missing or ambiguous")
            return value

        container = owned("mongo")
        result = run(["docker", "--context", CONTEXT, "exec", container, "mongosh", "--quiet", "--norc", "--eval", REPLAY],
                     env=engine.environment, timeout=6, success=False)
        prefix = b"PANDBOX_REPLAY "
        lines = [line.removeprefix(prefix) for line in result.stdout.splitlines() if line.startswith(prefix)]
        if result.returncode or len(lines) != 1 or len(lines[0]) > 4 * 1024 * 1024:
            return {"capture": "unavailable", "code": "replay_query_failed"}
        payload = json.loads(lines[0])
        snapshot = payload["snapshot"]
        if len(snapshot["claims"]) > 64 or len(snapshot["artifacts"]) > 64:
            return {"capture": "unavailable", "code": "replay_query_truncated"}
        item = engine.inspect("container", owned("tool-worker"))
        env = dict(entry.split("=", 1) for entry in item["Config"]["Env"] if "=" in entry)
        if env.get("PANDBOX_CODEX_CATALOG_URL") or env.get("PANDBOX_GITLAB_CLI_CATALOG_URL"):
            return {"capture": "unavailable", "code": "replay_catalog_source_overridden"}
        base = env.get("PANDBOX_SANDBOX_BASE_IMAGE", "pandbox-sandbox-base:dev")
        base_id = engine.inspect("image", base)["Id"]
        if not re.fullmatch(r"sha256:[a-f0-9]{64}", base_id):
            return {"capture": "unavailable", "code": "replay_base_unverified"}
        return {"capture": "ok", "base_image": base_id, "platform": "linux/arm64", **replay_fields(payload)}
    except (KeyError, ValueError, OSError, subprocess.SubprocessError):
        return {"capture": "unavailable", "code": "replay_observation_failed"}
