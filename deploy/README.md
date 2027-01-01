# Install Pandbox

## Install a public release

Run this command in a terminal on the Linux computer or Mac you want to use.
Start from your regular account with sudo access, Bash and curl.

```sh
curl -fsSL https://koltsov.dev/pandbox/install.sh | bash
```

This runs the [setup script](https://koltsov.dev/pandbox/install.sh) from
koltsov.dev. It lists missing packages and asks before installing them.
It checks the SHA-256 of the downloaded `install.py` against the digest in
the script. The installer verifies the signed manifest and release artifacts.
Public downloads and image pulls are anonymous.

Both platforms require a local rootful Linux Docker Engine 28+ with a matching
native AMD64 or ARM64 architecture, cgroup v2, Docker Compose v2 and Buildx.
The Engine kernel must provide `cgroup.kill` in non-root cgroups (Linux
5.14 or later, or a kernel with this feature backported). If startup reports
`cgroup_kill_missing`, check the kernel running Docker. On a native systemd
host, check `/sys/fs/cgroup/system.slice/cgroup.kill` for existence only.
The file is write-only. Writing to it terminates processes.
Allow 5 GiB for state plus space for images, builds and workspaces.

- **Mac.** Setup uses Homebrew for Python 3.9+, OpenSSL 3, jq and GNU
  coreutils (`gtimeout`). It can install Homebrew and Docker Desktop.
  Follow any first-run prompts in Docker Desktop. Setup downloads the
  release images before asking for permission to set file ownership.
  The installer runs as the Docker Desktop user. State lives in
  `~/.local/share/pandbox-v1` by default.
- **Linux.** On Debian 12+ and Ubuntu 22.04+, setup uses apt for missing
  tools and the official Docker repository for a fresh Engine installation.
  On other distributions provide Docker, Python 3.9+, OpenSSL 3, jq, GNU
  coreutils, util-linux, `getent` and `ss` first. The installer runs with
  sudo. For a named Docker context, export `DOCKER_CONTEXT` and make that
  context available to root. State defaults to `/var/lib/pandbox-v1`.

Setup uses your login name. If it is invalid, choose a name with 3–64 ASCII
letters, digits, dots, underscores or hyphens.

### Install a specific release or choose a port

If you already have the dependencies, you can run the release installer
directly. Choose an owner and a free port. For another version, change both
the tag and the SHA-256 digest of `install.py` from
[Pandbox Releases](https://github.com/koltsovdev/pandbox/releases).

```sh
(
  set -e
  v=v0.1.3
  expected=b32c24690aeaf7529510e2a0e001c386bf11d24647e161cadf2bcc01302bf127
  f=$(mktemp /tmp/pandbox.XXXXXXXXXX)
  trap 'rm -f "$f"' EXIT
  curl -q -fsSL --proto "=https" --proto-redir "=https" -o "$f" \
    "https://github.com/koltsovdev/pandbox/releases/download/$v/install.py"
  set -- python3 -I "$f" --version "$v" --owner alice --port 8080
  if [ "$(uname -s)" = Darwin ]; then
    printf '%s  %s\n' "$expected" "$f" | shasum -a 256 -c -
    sudo -v
    "$@"
  else
    printf '%s  %s\n' "$expected" "$f" | sha256sum -c -
    sudo --preserve-env=DOCKER_CONTEXT "$@"
  fi
)
```

### Sign in

Open the URL printed by the installer, sign in with the temporary password and
set a permanent password. Keep this terminal output private. Repeating the same
command keeps the existing owner, installation ID and encryption key. If the
temporary password is lost before first sign-in, use the running Manager to
reissue it. Set `project` to the installed project name and keep the same
Docker context as installation. The example uses sudo on Linux. On a Mac,
run the Docker calls directly as the Docker Desktop installation owner.

```sh
project=pandbox-v1
manager=$(sudo --preserve-env=DOCKER_CONTEXT docker ps -q \
  --filter "label=com.docker.compose.project=$project" \
  --filter 'label=com.docker.compose.service=pandbox')
generation=$(sudo --preserve-env=DOCKER_CONTEXT docker exec "$manager" \
  /app/pandbox auth bootstrap-status --output json | jq -er '.bootstrap_generation | select(. > 0)') &&
  sudo --preserve-env=DOCKER_CONTEXT docker exec "$manager" \
    /app/pandbox auth bootstrap-reissue --expected-generation "$generation"
```

The installer records progress in `install-status.json` in the state directory.

Pandbox listens on `127.0.0.1` over HTTP by default. Use `--bind-address` for an
explicit IPv4 interface. An explicit `--public-url` sets the browser origin and
is required with `--bind-address 0.0.0.0`. Use a dedicated `--state-dir` and
`--project-name` for a separate installation.

## Maintain a public installation

Choose the signed tag from [Pandbox Releases](https://github.com/koltsovdev/pandbox/releases).
Run the saved installer on the original Docker context and state directory.
Close active conversations, executions and terminals first. The Manager,
worker and Mongo stop while the installer takes its copy.

```sh
state=/var/lib/pandbox-v1
sudo --preserve-env=DOCKER_CONTEXT python3 -I "$state/public/install.py" \
  update --version vX.Y.Z --state-dir "$state"
```

On Docker Desktop, use the same installation-owner account and saved state path
as on first install. Run `sudo -v` before maintenance so the installer can
preserve the encryption key ownership and Desktop access. On Linux use the
command above. The installer keeps the existing bind, port, owner and context.

The private copy includes Mongo, the encryption key, settings, receipts, the
previous signed package and an accepted Codex owner's private HOME if one is
present. Keep this directory protected. An interrupted command prints the
exact command to repeat. Use maintenance commands for an unfinished operation.
A repeated first install also refuses after restore switches to a separate
Mongo volume.

`rollback --state-dir "$state"` returns to the directly previous release only
when the installer proves the candidate never started. From the first
start command, including a lost reply, return requires the recorded backup.
After a successful update, use `restore` if you need to return to the prior
release.

```sh
sudo --preserve-env=DOCKER_CONTEXT python3 -I "$state/public/install.py" \
  restore --backup "$receipt" --state-dir "$state"
```

Use the exact receipt printed by the installer. It prints the backup time and
the command with `--confirm-loss-after`. Confirming loses records written
after that UTC cutoff. The former Mongo volume is kept offline. The restored
release verifies the original owner, saved key and application readiness.
Codex and Claude can require a normal Login if the live authority, HOME or
projection cannot safely be preserved.

Workspace files, ordinary sandbox HOME and sidecar volumes are outside the
copy. After restore their files may be newer than the records in Mongo or
already gone. Save important workspace files separately before updating.

### Automatic CPU sharing

**Settings → Resources** shows the shared CPU and memory limits, usage and
the busiest sandboxes. Select a sandbox for its history or open it from
the table. The Docker charts include containers outside the sandbox pool.

Once the pool is verified, each workspace can use all spare CPU within it.
A previous CPU percentage no longer slows down a workspace. During an
upgrade the Manager checks existing members and raises lower workspace
quotas in place, preserving each container's memory and swap settings.
Each raise that Docker confirms is logged as `sandbox_cpu_raised` with
`sandbox_id`, `container_id` and the new quota in `pool_nano_cpus`.
Until every member is confirmed, Resources reports that some sandboxes
may still have a lower CPU limit. The Manager retries after 30 seconds
and doubles the wait after each failed attempt, up to 5 minutes. A
successful pass resets the wait. Each failed attempt logs
`sandbox_cpu_update_pending` with the affected sandbox, `failures` and
`retry_after_ms`. A separate operator quota can prevent the update.

Resources has no CPU or memory editor. Under the pool every new workspace
gets the pool CPU and half the shared memory, also where limits were saved
before. Existing workspaces keep the memory and swap they were created
with, through the upgrade and later restarts; only their CPU is raised as
described above. While the installation has a pool, also while it waits
for a check, an older tab's save or reapply of limits is refused with
`sandbox_limits_automatic` and changes neither the saved limits nor any
container. The details under **How are resources allocated?** show the
limit for new sandboxes. A host without a supported pool retains the
previous per-workspace policy. Saved settings remain intact for rollback.
Returning to an older Manager does not undo a live CPU change. Reapply its
saved limits there if necessary.

### Shared sandbox limits on Linux

With a local systemd Docker driver and cgroup v2, setup creates and enables
one slice named `pandbox<installation_id>.slice`. Find the ID in the state
directory's `installation.json`. The slice starts before Docker on boot.
The Manager and tool worker read just this slice through a read-only bind at
`/run/pandbox-slice`. The Manager starts a short probe and checks the actual
Docker scope in the slice before allowing work. The cgroupfs driver continues
to use its parent container. Keep the Docker driver unchanged.

Close all rooms and let tool preparation finish before the first upgrade
that enables a shared limit. The updater checks twice because existing
containers retain their original parent. Use an updater that supports the
slice. If an update returns to an older image, it leaves the host unit in
place for a retry. Follow the backup and restore instructions above for
returning to older installation data.

Setup and the updater check the slice before they stop anything, and a
refusal there leaves the running services alone. On an existing
installation, setup asks the running Manager for its installation ID first.
If the Manager restarts or is paused, or the tool worker runs without it,
setup stops nothing and refuses. Let the Manager run, or stop both services,
then repeat setup. A room that starts between the check and the stop makes
setup refuse after the stop. Setup then starts again only the services that
ran before. The slice unit may already have its new limits.

The shared limit covers rooms, their services and tool preparation. The
Manager, its database and Docker run outside it. The per-room limit applies
to the workspace container. An Engine with too little capacity for even
one room keeps individual settings on first install.

New service containers use the same CPU weight as workspace containers.
Busy containers share spare CPU by weight. A room with several services
has several competing containers. Existing services keep their original
weight until recreated. Changing a workspace limit does not recreate them.

If a previously confirmed limit becomes unavailable, existing work keeps
running and new starts wait. Check `systemctl status` for the slice, then
compare `cpu.max`, `memory.max` and `memory.swap.max` in its directory under
`/sys/fs/cgroup` with the installed unit. A larger Engine keeps the existing
limit until setup runs again. A smaller Engine may no longer have enough
capacity for the installed limit. Close the rooms and finish preparations
before resizing the slice through setup. Setup refuses to resize a populated
slice. Do not stop a slice with active work. After a removed slice is
restored, recreate the Manager and tool worker to rebind its new directory.
The boot ordering assumes Docker is started by `docker.service`.

For permanent removal, first remove the installation and confirm that its
slice's `cgroup.events` reports `populated 0`. Verify the unit's first line
contains the same Pandbox installation ID. Disable and stop that unit only,
remove its file from `/etc/systemd/system` and run `systemctl daemon-reload`.

### Upgrade to shared tool volumes

Profile preparation now installs and verifies each tool version in a shared
Docker volume. Sandboxes mount their selected versions read-only. A profile
keeps serving its last verified workspace image while its first tool volumes
prepare, provided the image uses the previous release's build contract. A
legacy image under another contract waits for its tool volumes. A legacy profile
without a publication stamp prepares its tools again on upgrade. A fresh Codex
sign-in waits for the Default profile to publish its tools.

Keep the old workspace images through the rollback window. This release
retains them while a saved legacy profile, sandbox or sign-in references them.
It also keeps the previous preparation builder and its cache. The former
BuildKit garbage collection setting targeted 8 GB. A build still running at
upgrade is drained before the new Worker uses the preparation slot.

Use the saved backup to restore the previous public release. If the previous
executables run against the newer database, unchanged profiles can still use
their previous images. The previous Worker prepares edited or new profiles
again before they can start new sandboxes. A running sandbox created with tool
volumes can keep running, but the previous Manager cannot recreate it. A fresh
Codex sign-in may also need to prepare its legacy tool image again.

### Public release notices

On a signed public installation with a stable version, the Manager checks for
updates by default. It makes an anonymous HTTPS GET to
`https://api.github.com/repos/koltsovdev/pandbox/releases/latest` about every
six hours. GitHub receives the host's outbound IP address and a `Pandbox` user
agent. The request carries no credentials or installation data. The owner can
turn it off under **Settings → Account → Updates**.

When a newer stable version is available, Account shows a link to the release
notes and a command to copy and run on the installation host. The updater
verifies the release signature before applying it. The Manager reads the
installer's read-only projection of the verified current release and keeps the
GitHub result in memory. It hides the notice if the installed identity is
unavailable or the GitHub check fails.

### Optional web performance metrics

The Manager can send HTTP response times, browser timings and feed openings
to InfluxDB v1. Without valid settings the Manager collects none of these
metrics and the browser does not enable performance timing.

Add the settings after a normal installation, because a fresh public install
refuses a state directory with unknown entries. Put them in
`metrics/influx.json` inside the installation's state directory; the Manager
sees that folder read-only at `/run/pandbox-metrics`. The folder and the file
must be readable by the Manager, which runs as uid 65532. Keep them private
to the owner of the state directory and the Manager group (for example 0750
and 0640) on Linux. On Docker Desktop, create them as the host user that owns
the state directory: Desktop file sharing gives the Manager that user's access.

```json
{"endpoint":"https://metrics.example.org/pandbox-influx/write","database":"pandbox_metrics","username":"pandbox","password":"change-me"}
```

Manager reads the file only when it starts, so restart the `pandbox` service
afterwards. `endpoint` is the exact HTTPS write URL with no query, fragment or
credentials; Manager adds `db` and `precision=ns`. `username` and `password`
are optional Basic Auth: leave both out behind a trusted proxy. A missing file
or an empty `endpoint` keeps the metrics off. An unreadable, linked or invalid
file also keeps them off and logs one `feed_open_metrics_invalid` warning that
names the problem but no value. Writes have a 5-second timeout, follow no
redirect and are not retried. A release without the metrics mount ignores the
file.

Each nonempty minute produces a `pandbox_http` point per route `group` and
status class `outcome`. Streams use `pandbox_stream` separately. Fields are
`count`, `bytes_sum`, `bytes_max`, and the counts of responses strictly over
each threshold (`over_250_ms`, `over_1000_ms`, `over_3000_ms`). Divide the sum
of a slow count by the sum of `count` for a longer interval. First write and
full handler duration have `first_ms_` and `total_ms_` fields with suffixes
`p50`, `p90` and `max`. Only the percentiles use a random sample of up to 512
responses per group and class. Bytes count HTTP body writes, excluding
WebSocket frames after upgrade.

Browser traffic reports carry up to 96 `pandbox_browser` points tagged by
`group` and `outcome`. Each has `count=1`. Same-origin API fetches, the document
and main script report `total_ms`, `first_ms` and transfer `bytes` when available.
For the document and script, `outcome` distinguishes network, cache and unknown.
The `ready` group measures time from navigation to the first live workspace
render, including any sign-in delay. The `workspace` and `events` groups count
disconnects. `pandbox_browser_delivery` reports `sent` and `dropped` samples.

Each opening is a `pandbox_feed_open` point with the tags `entry`
(`sidebar`, `questions`, `direct`, `reload` or automatic first selection on `home`)
and `outcome` (`shown`, `empty`, `error`, `hidden`, `interrupted`, `timeout`)
and integer millisecond fields: `elapsed_ms`, `shown_ms` (only when shown),
`conversation_ms`, `history_request_ms`, `history_ms` and the stage lengths
`history_wait_ms`, `history_fetch_ms` and `render_ms`. Each browser report
also writes `pandbox_feed_open_delivery` with `completed` and `dropped`. No
IDs, text or URLs are sent. For example, the hourly P90:

```sql
SELECT percentile("shown_ms", 90), percentile("history_fetch_ms", 90), percentile("render_ms", 90)
FROM "pandbox_feed_open" WHERE "outcome" = 'shown' AND time > now() - 7d GROUP BY time(1h)
```

## Source installations

For development or a custom build, use a Git checkout with a readable `HEAD`
and the selected context's Buildx `docker` driver. The installer builds the
committed tree. Install Git and tar in addition to the host tools above.
Copy `config.example.json` to a protected file (mode `0600`). Set the owner,
choose a unique project name and use an absolute state directory. From
the directory containing `deploy/`, run:

```sh
sudo --preserve-env=DOCKER_CONTEXT ./deploy/install.sh --config-file /absolute/pandbox.json
```

Use `tls_mode: "edge"`. For local access, bind to `127.0.0.1` and use the matching HTTP
origin. If you operate HTTPS ingress, set `public_url` to the browser's origin
and route it to Pandbox's bind address and port. Preserve WebSockets and
streamed responses. An older source installation with a managed gateway
requires a verified handoff to operator-managed ingress before reapply.

## Reset a lost owner password

On the installation host, set the Manager container ID using the project
filter in the quickstart. Open an interactive terminal and run

```sh
sudo --preserve-env=DOCKER_CONTEXT docker exec -it "$manager" /app/pandbox auth reset-password
```

This replaces the permanent password and signs out the owner's browser sessions.

## Sandbox CPU limits on Docker Desktop

On macOS the installer reads the available physical core count with
`sysctl -n hw.physicalcpu` at installation and update. The shared sandbox
pool uses the smaller of that count and Docker's vCPU count. It keeps a
quarter outside the pool, at least one CPU on machines with two or more,
and rounds the remaining capacity down to whole vCPUs. A single CPU is
shared using a half-CPU time quota. With eight cores and ten vCPUs, rooms,
their services and tool preparation can run on six vCPUs combined.

The Manager updates the existing pool parent in place. Changing its CPU
list requires no room restart. The installer adds the measured CPU count
to both services through a temporary Compose override at launch. Older
updaters can still validate the base Compose file. An updater without
this override uses only the Engine count on the first upgrade.

For manual Compose runs on a Mac, generate the override with
`python3 -B deploy/desktop_cpu.py > desktop-cpu.json` and include
`--file desktop-cpu.json` after the base file when starting both services.
Exporting an environment variable alone has no effect on the base file. The CPU list restricts tasks inside the pool. It does
not reserve physical cores on macOS or limit the virtual machine, its
kernel or unrelated containers.

Check the Manager's `resource_pool_checked` event. Look for `state=active`,
`host_physical_cpus` when measured, and `pool_cpu_set` after verification.
With `state=blocked`, new starts wait. For `capacity_unknown` check both
CPU counts. For `parent_unverified` or `participant_path_unconfirmed`
compare the requested list with the parent's effective list. Use the
installation ID from the same Docker context.

```sh
parent="pandbox-${installation_id:?set the installation ID}-pool"
docker exec "$parent" cat /sys/fs/cgroup/cpuset.cpus.effective
```

On rollback, an older Manager can restore its quota while leaving the
narrower list in place. Only if the previous policy allowed all vCPUs
and you intend to restore it, widen the list after rollback.

```sh
cpus=$(docker info --format '{{.NCPU}}') &&
  [ "$cpus" -gt 0 ] &&
  docker update --cpuset-cpus "0-$((cpus - 1))" "${parent:?set the pool parent}"
```

## Troubleshooting

- If installation stops, check the reported stage or `install-status.json` in
  the state directory. Fix the cause and repeat the same command to retain the
  owner and installation identity.
- A sandbox with services uses a Docker bridge network. The built-in pools
  on Engine 28 allow about 30 bridges in total, including other Docker
  workloads. On Engine 29 or newer, Pandbox requests smaller networks from
  the built-in pools when supported. Existing networks and custom address
  pools keep their allocations.
- Keep the installation's state directory and encryption key together in
  backups. See [Security](../SECURITY.md).
- Allow Docker storage for the sandbox base, the selected tool versions and
  pinned service images. **Storage** counts each shared tool volume once.
  During the rollback window, include the retained workspace images and
  BuildKit cache in capacity planning.
