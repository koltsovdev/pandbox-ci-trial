"""Collect structured timing evidence from the disposable release trial."""

from contextlib import contextmanager
from datetime import datetime, timezone
import json
import os
import re
from select import select
import signal
import subprocess
from threading import Event, Thread, Timer

from release_host import CONTEXT, INSTALL_STAGES, PROJECT, diagnostic_fields, diagnostic_json, install_status, run
from trial_1979_dispatch_snapshot import capture_replay
from trial_1979_stall_dump import stalled_phase, timestamp


TIMESTAMP = re.compile(r"\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(?:\.\d{1,9})?Z")
IDENTITY = re.compile(r"[a-f0-9]{16,64}|[a-f0-9]{8}(?:-[a-f0-9]{4}){3}-[a-f0-9]{12}")
EVENT = re.compile(r"preparation_(?:enqueue|claim|stage|slot_release|cpu_window)|catalog_attempt_result|"
                   r"capability_probe_[a-z0-9_]{1,48}|buildkit_[a-z0-9_]{1,48}|"
                   r"environment_profile_publication|diagnostics_ready|mongo_command|mongo_ping|"
                   r"[a-z0-9_]{1,63}_failed|tool_worker_operation")
NUMBER_FIELDS = ("priority", "queue_wait_ms", "artifact_generation", "configured_concurrency",
                 "wall_ms", "usage_usec", "nr_periods", "nr_throttled", "throttled_usec", "bytes",
                 "profile_revision", "generation", "active_count", "effective_concurrency")
ENUM_FIELDS = ("phase", "outcome", "probe_role", "capability_status", "component_id", "operation",
               "kind", "failure_kind")
MAX_LINE = 32768
MAX_EVENTS = 20000

SNAPSHOT = """
const d = db.getSiblingDB("pandbox");
const p = d.getCollection("environment_profiles").findOne({_id:"default"}, {
  _id:0, status:1, "desired.workspace_build_key":1, "ready.workspace_build_key":1, "work.stage":1,
  "work.phase":1, "work.reason_code":1, "work.target":1,
  "work.stage_started_at":1, "work.updated_at":1, "desired.tools.id":1, "desired.tools.version":1,
  "desired.services.id":1
});
const a = d.getCollection("tool_artifacts").find({}, {
  kind:1,tool:1,version:1,priority:1,stage:1,status:1,created_at:1,updated_at:1,
  generation:1,"last_failure.code":1,"last_failure.stage":1,"progress.stage_started_at":1
}).sort({created_at:1}).limit(65).toArray();
const w = d.getCollection("tool_worker_state").findOne({}, {_id:0,target_build_keys:1,preparation_slots:1});
print("PANDBOX_TIMELINE " + JSON.stringify({profile:p, artifacts:a, worker:w}));
"""

STATE_QUERY = """
const dbx = db.getSiblingDB("pandbox");
const ids = ["codex", "claude", "github-cli", "gitlab-cli"];
function sample() {
  const at = new Date();
  const worker = dbx.getCollection("tool_worker_state").findOne({_id:"tool-worker"}, {
      _id:0, heartbeat_at:1, instance_id:1, requested_revision:1, completed_revision:1, target_build_keys:1,
      "preparation_slots.operation_id":1, "preparation_slots.worker_id":1, "preparation_slots.kind":1,
      "preparation_slots.stage":1, "preparation_slots.build_key":1,
      "preparation_slots.started_at":1, "preparation_slots.lease_until":1, "preparation_slots.profile_id":1
  });
  const profile = dbx.getCollection("environment_profiles").findOne({_id:"default"}, {
      _id:0, status:1, "work.stage":1, "work.phase":1, "work.target":1,
      "work.claimant":1, "work.started_at":1, "work.lease_until":1,
      "work.deadline":1, "work.next_attempt_at":1, "work.reason_code":1,
      "work.stage_started_at":1, "work.updated_at":1, "work.fence":1, "work.attempts":1,
      "desired.workspace_build_key":1, "ready.workspace_build_key":1
  });
  const keys = worker && Array.isArray(worker.target_build_keys) ? worker.target_build_keys.slice(0, 8) : [];
  const slotKeys = (worker?.preparation_slots ?? []).map(s => s.build_key).filter(k => typeof k === "string");
  const workspace = profile && profile.desired && profile.desired.workspace_build_key;
  const observedKeys = typeof workspace === "string" ? keys.concat([workspace]) : keys;
  const artifacts = dbx.getCollection("tool_artifacts").find(
      {$or:[{_id:{$in:observedKeys}}, {status:"building"},
            {_id:{$in:slotKeys}, "attempt.dispatched":true,
             $or:[{status:"queued"}, {status:"failed", cleanup_pending:true}]}]},
      {_id:1,status:1,stage:1,tool:1,version:1,claimant:1,lease_expires_at:1,generation:1,
       "attempt.dispatched":1}).limit(65).toArray();
  const profileClaims = dbx.getCollection("environment_profiles").find(
      {active:true,"work.phase":"running","work.lease_until":{$gt:at},"work.deadline":{$gt:at}},
      {_id:1, "work.stage":1, "work.phase":1, "work.target":1, "work.claimant":1,
       "work.lease_until":1, "work.deadline":1}).limit(65).toArray();
  const catalogs = dbx.getCollection("tool_catalogs").find({"key.kind":"tools", "key.source":"mise-v1",
      "key.platform":"linux/arm64", "key.component_id":{$in:ids}},
      {_id:0, "key.component_id":1,"latest.release.version":1,"latest.valid_until":1,
       "refresh.generation":1,"refresh.phase":1,"refresh.next_attempt_at":1}).limit(5).toArray();
  if (worker) {
    worker.requested_revision = Number(worker.requested_revision);
    worker.completed_revision = Number(worker.completed_revision);
  }
  if (profile && profile.work) {
    profile.work.fence = Number(profile.work.fence);
    profile.work.attempts = Number(profile.work.attempts);
  }
  for (const artifact of artifacts) artifact.generation = Number(artifact.generation);
  for (const catalog of catalogs) if (catalog.refresh) catalog.refresh.generation = Number(catalog.refresh.generation);
  return {profile,worker,artifacts,profileClaims,catalogs,at,until:new Date()};
}
"""

STATE_SAMPLES = STATE_QUERY + """
for (let n = 0; n < 6500; ++n) {
  const at = new Date();
  const worker = dbx.getCollection("tool_worker_state").findOne({_id:"tool-worker"}, {
    _id:0,preparation_revision:1,"preparation_slots.kind":1,"preparation_slots.lease_until":1
  });
  if (worker) {
    const revision = Number(worker.preparation_revision ?? 0);
    const slot_kinds = (worker.preparation_slots ?? []).filter(s => s.lease_until > at).map(s => s.kind);
    print("PANDBOX_SLOT_REV " + JSON.stringify({at,revision,slot_kinds}));
  }
  if (n % 5 === 0) {
    const value = sample();
    print("PANDBOX_WORKER_STATE " + JSON.stringify(value));
    const profile = value.profile;
    if (profile && profile.status === "ready" && profile.ready && profile.ready.workspace_build_key) break;
  }
  sleep(Math.max(0, 100 - (new Date() - at)));
}
"""

BEFORE_SIGNAL = STATE_QUERY + """
const before = new Date();
const currentOps = db.getSiblingDB("admin").aggregate([
  {$currentOp:{allUsers:true,idleConnections:false,idleSessions:false}},
  {$match:{active:true, "command.comment":{$ne:"trial-worker-stall-current-op"}}},
  {$project:{_id:0, ns:1, op:1, secs_running:1, waitingForLock:1, client:1}},
  {$limit:65}
], {maxTimeMS:1000,comment:"trial-worker-stall-current-op"}).toArray();
print("PANDBOX_BEFORE_SIGNAL " + JSON.stringify({before,currentOps,state:sample()}));
"""


def utc_now():
    return datetime.now(timezone.utc).isoformat(timespec="microseconds").replace("+00:00", "Z")


def safe_fields(value):
    row = diagnostic_fields(value)
    for key in ("artifact_key", "operation_id", "worker_id", "claimant"):
        field = value.get(key)
        if isinstance(field, str) and IDENTITY.fullmatch(field):
            row[key] = field
    if value.get("profile_id") == "default":
        row["profile_id"] = "default"
    for key in NUMBER_FIELDS:
        field = value.get(key)
        if type(field) is int and 0 <= field < 2**53:
            row[key] = field
    for key in ENUM_FIELDS:
        field = value.get(key)
        if isinstance(field, str) and re.fullmatch(r"[a-z][a-z0-9_-]{0,63}", field):
            row[key] = field
    for key in ("time", "enqueued_at", "started_at", "created_at", "updated_at", "stage_started_at",
                "lease_until", "lease_expires_at", "valid_until", "next_attempt_at", "heartbeat_at", "deadline"):
        field = value.get(key)
        if isinstance(field, str) and TIMESTAMP.fullmatch(field):
            row[key] = field
    return row


def worker_events(engine, started):
    try:
        found = engine.call(["ps", "--all", "--no-trunc", "--filter", f"label=com.docker.compose.project={PROJECT}",
                             "--filter", "label=com.docker.compose.service=tool-worker",
                             "--format", "{{.ID}}"], timeout=4).strip()
    except (ValueError, OSError, subprocess.SubprocessError):
        return {"complete": False, "code": "worker_lookup_failed", "events": []}
    if not re.fullmatch(r"[a-f0-9]{64}", found):
        return {"complete": False, "code": "worker_not_unique", "events": []}
    identity = {}
    try:
        inspect = engine.call(["inspect", "--format", "{{.State.StartedAt}} {{.RestartCount}}", found], timeout=4)
        timestamp, count = inspect.split()
        if TIMESTAMP.fullmatch(timestamp) and re.fullmatch(r"[0-9]{1,5}", count):
            identity = {"container_started_at": timestamp, "container_restart_count": int(count)}
    except (ValueError, OSError, subprocess.SubprocessError):
        pass

    command = ["docker", "--context", CONTEXT, "logs", "--timestamps", "--since", started, found]
    events, overflow, invalid = [], 0, 0
    # The reader keeps only selected fields, with no raw log file on disk.
    with subprocess.Popen(command, env=engine.environment, stdout=subprocess.PIPE, stderr=subprocess.STDOUT,
                          stdin=subprocess.DEVNULL, start_new_session=True) as process:
        def stop():
            try:
                os.killpg(process.pid, signal.SIGKILL)
            except ProcessLookupError:
                pass

        timeout = Timer(12, stop)
        timeout.start()
        try:
            while line := process.stdout.readline(MAX_LINE + 1):
                if len(line) > MAX_LINE:
                    overflow += 1
                    while line and not line.endswith(b"\n"):
                        line = process.stdout.readline(MAX_LINE + 1)
                    continue
                timestamp, _, raw = line.partition(b" ")
                data = diagnostic_json(raw)
                if not isinstance(data, dict):
                    continue
                event = data.get("event")
                if not isinstance(event, str) or not EVENT.fullmatch(event):
                    continue
                time_text = timestamp.decode("ascii", errors="ignore")
                if not TIMESTAMP.fullmatch(time_text) or len(events) >= MAX_EVENTS:
                    invalid += 1
                    continue
                events.append({"observed_at": time_text, **safe_fields(data)})
        finally:
            timeout.cancel()
        code = process.wait(timeout=3)
    return {"complete": code == 0 and overflow == 0 and invalid == 0,
            "oversize_lines": overflow, "unrecorded_events": invalid, "events": events, **identity}


def snapshot(engine):
    try:
        container = engine.call(["ps", "--no-trunc", "--filter", f"label=com.docker.compose.project={PROJECT}",
                                 "--filter", "label=com.docker.compose.service=mongo",
                                 "--format", "{{.ID}}"], timeout=4).strip()
        if not re.fullmatch(r"[a-f0-9]{64}", container):
            return {"capture": "unavailable", "code": "mongo_container_not_unique"}
        command = ["docker", "--context", CONTEXT, "exec", container, "mongosh", "--quiet", "--norc", "--eval", SNAPSHOT]
        result = run(command, env=engine.environment, timeout=6, success=False)
        if result.returncode:
            classes = ("MongoServerError", "MongoServerSelectionError", "SyntaxError", "TypeError", "ReferenceError")
            return {"capture": "unavailable", "code": "mongo_query_failed", "exit_code": result.returncode,
                    "class": next((name for name in classes if name.encode() in result.stderr), "unknown")}
        rows = [line.removeprefix(b"PANDBOX_TIMELINE ") for line in result.stdout.splitlines()
                if line.startswith(b"PANDBOX_TIMELINE ")]
        if len(rows) != 1:
            return {"capture": "unavailable", "code": "mongo_projection_missing"}
        data = json.loads(rows[0])
    except (ValueError, OSError, subprocess.SubprocessError):
        return {"capture": "unavailable", "code": "mongo_observation_failed"}
    profile = data.get("profile") or {}
    worker = data.get("worker") or {}
    projected = safe_fields(profile)
    for key in ("desired", "ready"):
        identity = (profile.get(key) or {}).get("workspace_build_key")
        if isinstance(identity, str) and IDENTITY.fullmatch(identity):
            projected[key] = identity
    if isinstance(work := profile.get("work"), dict):
        target = work.get("target")
        projected["work"] = safe_fields(work) | {
            "confirmation": isinstance(target, str) and target.startswith("sandbox_confirmation:"),
        }
    desired = profile.get("desired") or {}
    tools = ("codex", "claude", "gitlab-cli", "github-cli")
    projected["tools"] = {t["id"]: t["version"] for t in desired.get("tools", [])
                          if t.get("id") in tools and re.fullmatch(r"[0-9.]{1,24}", t.get("version") or "")}
    projected["service_count"] = len(desired.get("services") or [])
    return {"capture": "ok", "default": projected, "artifacts_truncated": len(data["artifacts"]) > 64,
            "artifacts": [safe_fields(a | {"artifact_key": a.get("_id")}) |
                          {"last_failure": safe_fields(a.get("last_failure") or {})} for a in data["artifacts"][:64]],
            "current_slots": [safe_fields(s | {"artifact_key": s.get("build_key")})
                              for s in worker.get("preparation_slots", [])],
            "target_build_keys": [key for key in worker.get("target_build_keys", []) if IDENTITY.fullmatch(key)]}


def safe_state_sample(value):
    worker = value.get("worker") or {}
    profile = value.get("profile") or {}
    work = profile.get("work") or {}
    target = work.get("target")
    projected = safe_fields(work)
    for key in ("fence", "attempts"):
        if type(work.get(key)) is int and 0 <= work[key] < 2**53:
            projected[key] = work[key]
    if isinstance(target, str) and re.fullmatch(r"(?:sandbox_confirmation:)?[a-f0-9]{64}", target):
        projected["target"] = target
    keys = [key for key in worker.get("target_build_keys") or []
            if isinstance(key, str) and IDENTITY.fullmatch(key)]
    artifacts = value.get("artifacts") or []
    rows = {row.get("_id"): safe_fields(row | {"artifact_key": row.get("_id")}) |
            {"dispatched": (row.get("attempt") or {}).get("dispatched") is True}
            for row in artifacts if isinstance(row, dict)}
    profile_claims = value.get("profileClaims") or []
    desired = (profile.get("desired") or {}).get("workspace_build_key")
    ready = (profile.get("ready") or {}).get("workspace_build_key")
    catalogs = []
    for item in value.get("catalogs") or []:
        component = item.get("key", {}).get("component_id")
        if component in ("codex", "claude", "github-cli", "gitlab-cli"):
            latest = item.get("latest") or {}
            release = latest.get("release") or {}
            catalogs.append({"component_id": component, "latest": safe_fields(latest | release),
                             "refresh": safe_fields(item.get("refresh") or {})})
    return {"time": value["at"], "until": value["until"], "worker_present": bool(worker),
            **safe_fields({"worker_id": worker.get("instance_id")}),
            **safe_fields(worker), "default_status": safe_fields(profile).get("status"), "default_work": projected,
            "default_desired": desired if isinstance(desired, str) and IDENTITY.fullmatch(desired) else None,
            "default_ready": ready if isinstance(ready, str) and IDENTITY.fullmatch(ready) else None,
            "default_artifact": rows.get(desired, {}),
            "slots": [safe_fields(s | {"artifact_key": s.get("build_key")})
                      for s in worker.get("preparation_slots") or []],
            "active_claims": [r for r in rows.values() if r.get("status") == "building"
                              and r.get("lease_expires_at", "") > value["at"]],
            "outstanding_artifact_claims": [r for r in rows.values() if r.get("status") == "building"
                                            or r["dispatched"] and r.get("status") != "ready"],
            "profile_claims": [safe_fields(row["work"] | {"profile_id": row.get("_id")}) for row in profile_claims],
            "truncated": len(artifacts) > 64 or len(catalogs) > 4 or len(profile_claims) > 64,
            "targets": [{"artifact_key": key, "present": key in rows, **rows.get(key, {})} for key in keys],
            "catalogs": catalogs}


def pre_signal_observation(engine):
    try:
        container = engine.call(["ps", "--no-trunc", "--filter", f"label=com.docker.compose.project={PROJECT}",
                                 "--filter", "label=com.docker.compose.service=mongo",
                                 "--format", "{{.ID}}"], timeout=3).strip()
        if not re.fullmatch(r"[a-f0-9]{64}", container):
            return {"capture": "unavailable", "code": "mongo_container_not_unique"}
        command = ["docker", "--context", CONTEXT, "exec", container, "mongosh", "--quiet", "--norc", "--eval", BEFORE_SIGNAL]
        result = run(command, env=engine.environment, timeout=5, success=False)
        prefix = b"PANDBOX_BEFORE_SIGNAL "
        rows = [line.removeprefix(prefix) for line in result.stdout.splitlines() if line.startswith(prefix)]
        if result.returncode or len(rows) != 1:
            return {"capture": "unavailable", "code": "mongo_observation_failed"}
        value = json.loads(rows[0])
        ops = []
        for row in value["currentOps"][:64]:
            op = {}
            for key, pattern in (("ns", r"(?:pandbox|admin|config|local)\.[A-Za-z0-9_.$-]{1,100}"),
                                 ("op", r"[a-zA-Z]{1,24}"), ("client", r"[a-fA-F0-9.:\[\]]{1,70}")):
                if isinstance(field := row.get(key), str) and re.fullmatch(pattern, field):
                    op[key] = field
            if type(row.get("secs_running")) is int and row["secs_running"] >= 0:
                op["secs_running"] = row["secs_running"]
            if type(row.get("waitingForLock")) is bool:
                op["waitingForLock"] = row["waitingForLock"]
            if op:
                ops.append(op)
        return {"capture": "ok", "current_op_at": value["before"], "current_ops": ops,
                "current_ops_truncated": len(value["currentOps"]) > 64, "state": safe_state_sample(value["state"])}
    except (KeyError, ValueError, OSError, subprocess.SubprocessError):
        return {"capture": "unavailable", "code": "mongo_observation_failed"}


def state_observations(engine, state, stop, samples, revision_samples, maybe_capture):
    # Start one read-only shell after the installer reaches its owned Mongo.
    while not stop.is_set():
        if install_status(state).get("stage") in ("application_readiness", "default_preparation"):
            break
        stop.wait(0.25)
    if stop.is_set():
        return
    try:
        container = engine.call(["ps", "--no-trunc", "--filter", f"label=com.docker.compose.project={PROJECT}",
                                 "--filter", "label=com.docker.compose.service=mongo",
                                 "--format", "{{.ID}}"], timeout=3).strip()
        if not re.fullmatch(r"[a-f0-9]{64}", container):
            return
        command = ["docker", "--context", CONTEXT, "exec", container, "mongosh", "--quiet", "--norc", "--eval", STATE_SAMPLES]
        with subprocess.Popen(command, env=engine.environment, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL,
                              stdin=subprocess.DEVNULL, bufsize=0) as process:
            while not stop.is_set() and len(samples) < 1300:
                if not select([process.stdout], [], [], 0.25)[0]:
                    continue
                line = process.stdout.readline(MAX_LINE)
                if not line:
                    break
                revision_prefix = b"PANDBOX_SLOT_REV "
                if line.startswith(revision_prefix):
                    row = diagnostic_json(line.removeprefix(revision_prefix))
                    if (isinstance(row, dict) and TIMESTAMP.fullmatch(row.get("at") or "")
                            and type(row.get("revision")) is int and 0 <= row["revision"] < 2**53):
                        kinds = [k for k in row.get("slot_kinds", []) if isinstance(k, str)
                                 and re.fullmatch(r"[a-z_]{1,40}", k)]
                        revision_samples.append({"time": row["at"], "preparation_revision": row["revision"],
                                                 "slot_kinds": kinds})
                    continue
                prefix = b"PANDBOX_WORKER_STATE "
                if line.startswith(prefix):
                    value = diagnostic_json(line.removeprefix(prefix))
                    if not isinstance(value, dict) or not all(TIMESTAMP.fullmatch(value.get(k) or "")
                                                              for k in ("at", "until")):
                        continue
                    sample = safe_state_sample(value)
                    samples.append(sample)
                    maybe_capture(sample)
            if process.poll() is None:
                process.terminate()
                try:
                    process.wait(timeout=2)
                except subprocess.TimeoutExpired:
                    process.kill()
    except (OSError, ValueError, subprocess.SubprocessError):
        return


@contextmanager
def capture_install(engine, state, output, source, platform):
    started = utc_now()
    markers = [{"time": started, "event": "install_started"}]
    stop = Event()
    replay_threads, replay_snapshots = [], {}
    idle_since = idle_phase = previous_sample = None

    def maybe_capture(sample):
        nonlocal idle_since, idle_phase, previous_sample
        status = install_status(state)
        phase = (stalled_phase(sample) if status.get("stage") == "default_preparation"
                 and status.get("status") == "running" else None)
        now = timestamp(sample["time"])
        if (idle_since is None or phase != idle_phase or previous_sample is None
                or (now - previous_sample).total_seconds() > 1.5):
            idle_since, idle_phase = now, phase
        previous_sample = now
        if phase is not None and phase not in replay_snapshots and (now - idle_since).total_seconds() >= 30:
            since = utc_now()
            markers.append({"event": "stall_replay_trigger", "time": since, "phase": phase,
                            "idle_since": idle_since.isoformat(), "observation": sample["time"]})
            replay_snapshots[phase] = {"capture": "in_progress"}

            def observe_replay():
                replay_snapshots[phase] = capture_replay(engine)
                print("Trial stall replay", phase, replay_snapshots[phase]["capture"],
                      "matched", replay_snapshots[phase].get("matched"), flush=True)

            thread = Thread(target=observe_replay)
            replay_threads.append(thread)
            thread.start()

    def monitor():
        previous = None
        while not stop.is_set():
            status = install_status(state)
            stage, phase = status.get("stage"), status.get("status")
            if isinstance(stage, str) and stage in INSTALL_STAGES and phase in ("running", "failed", "complete", "completed"):
                if (stage, phase) != previous:
                    previous = (stage, phase)
                    markers.append({"time": utc_now(), "event": "installer_stage", **safe_fields(status)})
            stop.wait(0.15)

    observer = Thread(target=monitor)
    samples, revisions = [], []
    sampler = Thread(target=state_observations, args=(engine, state, stop, samples, revisions, maybe_capture))
    observer.start()
    sampler.start()
    outcome = "failed"
    try:
        yield markers
        outcome = "passed"
    finally:
        stop.set()
        observer.join()
        sampler.join(timeout=6)
        for thread in replay_threads:
            thread.join(timeout=16)
        if outcome == "failed" and not replay_snapshots:
            default_started = next((m["time"] for m in markers if m.get("stage") == "default_preparation"
                                    and m.get("status") == "running"), None)
            since = utc_now()
            if default_started is not None and (timestamp(since) - timestamp(default_started)).total_seconds() >= 595:
                markers.append({"event": "stall_replay_trigger", "time": since, "phase": "default_deadline"})
                replay_snapshots["default_deadline"] = capture_replay(engine)
        markers.append({"time": utc_now(), "event": "install_finished", "outcome": outcome})
        timeline = {"schema": 1, "source": source, "platform": platform, "markers": markers,
                    "worker": worker_events(engine, started), "terminal_snapshot": snapshot(engine),
                    "state_samples": samples, "preparation_revisions": revisions, "stall_replays": replay_snapshots,
                    "state_sampling_stopped": not sampler.is_alive()}
        output.write_text(json.dumps(timeline, indent=2) + "\n")
        output.chmod(0o644)
        print("Worker preparation timeline captured", len(timeline["worker"]["events"]),
              "complete", timeline["worker"]["complete"], flush=True)
