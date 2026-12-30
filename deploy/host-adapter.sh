#!/bin/bash
# Host primitives only. Deployment policy and the Compose graph live in install.sh.
INSTALL_HOST=$(uname -s)

host_stat() {
 local format
 if [ "$INSTALL_HOST" = Darwin ]; then
  case $1 in %a) format=%Lp;; %u|%u:%g) format=$1;; *) return 2;; esac
  command stat -f "$format" "$2"
 else command stat -c "$1" "$2"; fi
}
host_prerequisites() {
 local dependency missing= dependencies
 dependencies="python3 jq docker openssl curl base64 mktemp awk sed grep df stat cmp tr chown chmod sleep dirname cp date tar wc bash head cut sort tail env uname id"
 [ -n "$COMPONENT_MANIFEST" ] || dependencies="$dependencies git"
 case $INSTALL_HOST in
  Linux) dependencies="$dependencies timeout flock setsid sha256sum getent ss";;
  Darwin) dependencies="$dependencies gtimeout python3 shasum sudo";;
  *) fail "unsupported installer host: $INSTALL_HOST";;
 esac
 for dependency in $dependencies; do
  command -v "$dependency" >/dev/null 2>&1 || missing="$missing $dependency"
 done
 if [ -n "$missing" ]; then
  INSTALL_REASON_CODE=prerequisites_missing
  case $INSTALL_HOST in Darwin) fail "missing prerequisites:$missing; install macOS dependencies first: brew install coreutils jq python@3 openssl@3; Docker Desktop must supply Compose v2 and Buildx";;
   *) fail "missing prerequisites:$missing; install the listed commands before repeating apply";; esac
 fi
}
host_requirements() {
 case $INSTALL_HOST in
  Linux)
   [ "$(id -u)" -eq 0 ] || fail "run the installer as root (sudo)"
   TIMEOUT_BIN=$(command -v timeout)
   SESSION_RUNNER=(setsid)
   ;;
  Darwin)
   [ "$(id -u)" -ne 0 ] || fail "run the installer as the Docker Desktop user, without sudo"
   sudo -n true >/dev/null 2>&1 || { INSTALL_REASON_CODE=sudo_handoff_required; fail "secret ownership requires sudo credentials; run sudo -v interactively, then repeat this command without sudo"; }
   TIMEOUT_BIN=$(command -v gtimeout)
   SESSION_RUNNER=(python3 "$ROOT_DIR/deploy/host-adapter.py" session)
   ;;
 esac
}
host_lock() {
 if [ "$INSTALL_HOST" = Darwin ]; then python3 "$ROOT_DIR/deploy/host-adapter.py" lock "$1"
 else flock -n "$1"; fi
}
host_chown() {
 if [ "$INSTALL_HOST" = Darwin ]; then sudo -n chown "$@"; else chown "$@"; fi
}
host_chmod_owned() {
 if [ "$INSTALL_HOST" = Darwin ]; then sudo -n chmod "$@"; else chmod "$@"; fi
}
host_read_owned() {
 if [ "$INSTALL_HOST" = Darwin ]; then sudo -n cat "$1"; else cat "$1"; fi
}
atomic_write_owned() { destination=$1; mode=$2; owner=$3; temporary=$(mktemp "${destination}.tmp.XXXXXX"); cat >"$temporary"; host_chown "$owner" "$temporary"; host_chmod_owned "$mode" "$temporary"; mv -f "$temporary" "$destination"; }
host_prepare_diagnostics() {
 local directory=$1
 [ ! -L "$directory" ] || fail "diagnostics state must not be a symlink"
 host_chown 65532:65532 "$directory"
 host_chmod_owned 0700 "$directory"
 # Desktop's user must create and rename the lease after ownership changes.
 if [ "$INSTALL_HOST" = Darwin ]; then
  sudo -n chmod -h +a "user:$(id -un) allow list,search,add_file,delete_child,readattr,readextattr,readsecurity" "$directory" || {
   INSTALL_REASON_CODE=diagnostics_access_denied
   fail "cannot grant Docker Desktop access to the diagnostics directory"
  }
 fi
 [ ! -L "$directory/lease" ] || fail "diagnostics lease must not be a symlink"
 if [ ! -e "$directory/lease" ]; then
  printf '' | atomic_write_owned "$directory/lease" 0600 65532:65532
 fi
}
host_allow_user_read() {
 # Desktop's host file server runs as its owning user. Keep the container's
 # numeric owner/mode. Desktop must stat the direct bind source as well as
 # read its contents; metadata rights do not permit writing the secret.
 # +a merges the matching ACE on repeat. =a rewrites an indexed entry and
 # fails without that index once the file already has an ACL.
 if [ "$INSTALL_HOST" = Darwin ]; then sudo -n chmod +a "user:$(id -un) allow read,readattr,readextattr,readsecurity" "$1"; fi
}
host_port_in_use() {
 local observation result
 if [ "$INSTALL_HOST" = Darwin ]; then
  if python3 "$ROOT_DIR/deploy/host-adapter.py" port-in-use "$1"; then return 0; else result=$?; fi
  [ "$result" = 1 ] || fail "cannot check host TCP port $1"
  return 1
 fi
 observation=$(ss -ltnH "sport = :$1") || fail "cannot check host TCP port $1"
 [ -n "$observation" ]
}
host_resolves_ipv4() {
 if [ "$INSTALL_HOST" = Darwin ]; then "$TIMEOUT_BIN" --signal=TERM --kill-after=2s 5s python3 "$ROOT_DIR/deploy/host-adapter.py" resolves-ipv4 "$1"
 else getent ahostsv4 "$1" >/dev/null; fi
}
