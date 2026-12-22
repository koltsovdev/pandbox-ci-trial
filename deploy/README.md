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
