#!/bin/bash
set -eu
ROOT_DIR=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
INSTALLER="$ROOT_DIR/deploy/install.sh"
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
. "$ROOT_DIR/deploy/host-adapter.sh"
fail() { printf '%s\n' "$*" >&2; exit 1; }
require() { command -v "$1" >/dev/null || fail "missing $1"; }
valid_port() { case $1 in ''|*[!0-9]*) return 1;; esac; [ "$1" -gt 0 ] && [ "$1" -le 65535 ]; }

python3 "$ROOT_DIR/deploy/host-adapter_test.py"
# Contract fixtures execute Darwin branches on Linux; never native proof.
INSTALL_HOST=Darwin
HOME="$work/home"; mkdir -p "$HOME"
mkdir "$work/bin"
real_stat=$(command -v stat)
cat >"$work/bin/stat" <<'STAT'
#!/bin/bash
[ "$1" = -f ] || exit 2
case $2 in %Lp) format=%a;; %u|%u:%g) format=$2;; *) exit 2;; esac
"$REAL_STAT" -c "$format" "$3"
STAT
printf '#!/bin/sh\necho Darwin\n' >"$work/bin/uname"
cat >"$work/bin/id" <<'ID'
#!/bin/sh
case $1 in -u) echo 501;; -un) echo desktop-user;; *) exit 2;; esac
ID
cat >"$work/bin/sudo" <<'SUDO'
#!/bin/sh
printf '%s\n' "$*" >>"$SUDO_LOG"
[ "$*" = '-n true' ] || exit 2
SUDO
cat >"$work/bin/docker" <<'DOCKER'
#!/bin/sh
printf '%s\n' "$*" >>"$DOCKER_LOG"
case "$*" in 'context show') echo selected-desktop;; *) exit 1;; esac
DOCKER
# A wrapper, not a symlink: a multi-call coreutils may refuse a foreign program
# name. uutils 0.10 exits 1 for gtimeout, which looks like a missing Compose.
cat >"$work/bin/gtimeout" <<GTIMEOUT
#!/bin/sh
exec "$(command -v timeout)" "\$@"
GTIMEOUT
chmod 0755 "$work/bin/"*
# This fixture stops at the unavailable Desktop provider. Its Darwin checksum
# prerequisite must not depend on Perl being installed on the Linux test host.
printf '#!/bin/sh\nexit 2\n' >"$work/bin/shasum"
chmod 0755 "$work/bin/shasum"
export REAL_STAT="$real_stat" SUDO_LOG="$work/sudo.log" DOCKER_LOG="$work/docker.log"
(
 PATH="$work/bin:$PATH"
 INSTALL_HOST=Darwin
 cp "$ROOT_DIR/deploy/config.example.json" "$work/config.json"; chmod 0600 "$work/config.json"
 [ "$(host_stat %a "$work/config.json")" = 600 ]
 [ "$(host_stat %u "$work/config.json")" = "$("$real_stat" -c %u "$work/config.json")" ]
 if env -i PATH="$PATH" HOME="$HOME" REAL_STAT="$REAL_STAT" SUDO_LOG="$SUDO_LOG" DOCKER_LOG="$DOCKER_LOG" "$INSTALLER" --config-file "$work/config.json" >"$work/output" 2>&1; then fail 'unavailable Desktop accepted'; fi
 grep -F 'Docker Compose v2 is required' "$work/output" >/dev/null || { cat "$work/output" >&2; exit 1; }
 grep -Fx 'context show' "$DOCKER_LOG" >/dev/null
 grep -Fx -- '--context selected-desktop compose version' "$DOCKER_LOG" >/dev/null
 [ "$(cat "$SUDO_LOG")" = '-n true' ]
 # Only the narrowly scoped metadata/read operations use sudo. Never Docker.
 sudo() { printf '%s\n' "$*" >>"$work/file-ops"; }
 host_chown 65532:65532 "$work/key"
 host_chmod_owned 0440 "$work/key"
 host_allow_user_read "$work/key"
 mkdir "$work/diagnostics"
 host_prepare_diagnostics "$work/diagnostics"
 grep -Fx -- "-n chmod -h +a user:desktop-user allow list,search,add_file,delete_child,readattr,readextattr,readsecurity $work/diagnostics" "$work/file-ops" >/dev/null
 [ -f "$work/diagnostics/lease" ]
 echo held >"$work/diagnostics/lease"
 host_prepare_diagnostics "$work/diagnostics"
 [ "$(cat "$work/diagnostics/lease")" = held ]
 rm "$work/diagnostics/lease"
 if (sudo() { [ "$3" != -h ]; }; host_prepare_diagnostics "$work/diagnostics") 2>"$work/denied"; then fail "diagnostics ACL denial accepted"; fi
 grep -F 'cannot grant Docker Desktop' "$work/denied" >/dev/null
 [ ! -e "$work/diagnostics/lease" ] || fail "lease created before ACL grant"
 ln -s "$work/missing" "$work/diagnostics/lease"
 if (host_prepare_diagnostics "$work/diagnostics") 2>"$work/denied"; then fail "lease symlink accepted"; fi
 grep -F 'lease must not be a symlink' "$work/denied" >/dev/null
 if (sudo() { return 1; }; host_allow_user_read "$work/key"); then fail "ACL denial accepted"; fi
 host_read_owned "$work/key"
 grep -Fx -- "-n chown 65532:65532 $work/key" "$work/file-ops" >/dev/null
 grep -Fx -- "-n chmod 0440 $work/key" "$work/file-ops" >/dev/null
 grep -Fx -- "-n chmod +a user:desktop-user allow read,readattr,readextattr,readsecurity $work/key" "$work/file-ops" >/dev/null
 grep -Fx -- "-n cat $work/key" "$work/file-ops" >/dev/null
 printf '#!/bin/sh\necho 0\n' >"$work/bin/id"
 if env -i PATH="$PATH" HOME="$HOME" REAL_STAT="$REAL_STAT" "$INSTALLER" --config-file "$work/config.json" >"$work/output" 2>&1; then fail 'sudo Desktop accepted'; fi
 grep -F 'without sudo' "$work/output" >/dev/null
)

# Missing host tools are collected before any state or Docker mutation.
(
 . "$ROOT_DIR/deploy/host-adapter.sh"
 INSTALL_HOST=Darwin; COMPONENT_MANIFEST=prepared
 command() {
  if [ "$1" = -v ]; then case $2 in gtimeout|python3) return 1;; esac; fi
  builtin command "$@"
 }
 if (host_prerequisites) >"$work/prerequisites" 2>&1; then fail 'missing prerequisites accepted'; fi
 grep -F 'gtimeout python3' "$work/prerequisites" >/dev/null
 grep -F 'brew install coreutils' "$work/prerequisites" >/dev/null
)
printf 'PANDBOX_INSTALLER_TEST_PASS:host-adapter-contracts\n'
