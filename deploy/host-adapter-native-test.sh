#!/bin/bash
# Actual macOS ACL regression, run by the existing Mac shell CI job.
set -eu
ROOT_DIR=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
. "$ROOT_DIR/deploy/host-adapter.sh"
[ "$INSTALL_HOST" = Darwin ] || { echo 'native ACL regression requires macOS' >&2; exit 1; }
[ "$(id -u)" -ne 0 ] || { echo 'native ACL regression requires an unprivileged user' >&2; exit 1; }
work=$(mktemp -d)
cleanup() {
 /bin/chmod -N "$work/"* 2>/dev/null || true
 /bin/rm -rf "$work"
}
trap cleanup EXIT

# Test files belong to the CI user, so elevation is unnecessary. Only the
# privilege wrapper is replaced; production arguments reach real Apple chmod
# and the native filesystem. This is not Docker Desktop mount/UID acceptance.
sudo() {
 [ "$1" = -n ] && [ "$2" = chmod ] || return 2
 shift 2
 /bin/chmod "$@"
}
acl_entries() { /bin/ls -le "$1" | sed -n '/^[[:space:]]*[0-9][0-9]*: /p'; }
metadata() { /usr/bin/stat -f '%u:%g:%Lp' "$1"; }
fingerprint() { /usr/bin/shasum -a 256 "$1"; }

# No POSIX read or write bit: reading succeeds only through the real ACL.
key="$work/key"
printf 'native ACL fixture\n' >"$key"
bytes_before=$(fingerprint "$key")
/bin/chmod -N "$key"
/bin/chmod 0000 "$key"
metadata_before=$(metadata "$key")
if /bin/cat "$key" >"$work/read-output" 2>"$work/denied"; then
 echo 'negative control: file readable before ACL grant' >&2; exit 1
fi
host_allow_user_read "$key"
acl_before=$(acl_entries "$key")
[ "$(printf '%s\n' "$acl_before" | wc -l | tr -d ' ')" = 1 ]
for attempt in 1 2 3; do
 host_allow_user_read "$key"
 [ "$acl_before" = "$(acl_entries "$key")" ]
 [ "$metadata_before" = "$(metadata "$key")" ]
 [ "$bytes_before" = "$(fingerprint "$key")" ]
done
if (printf 'unexpected write\n' >>"$key") 2>"$work/denied"; then
 echo 'negative control: read grant allowed writing' >&2; exit 1
fi
# Reject the old implementation against the ACL left by the first apply.
if /bin/chmod =a "user:$(id -un) allow read" "$key" >"$work/old-output" 2>&1; then
 echo 'negative control: old unindexed rewrite accepted an existing ACL' >&2; exit 1
fi

# Installer's 0440 mode, with an unrelated existing ACL. Preserve its owner,
# group, mode, bytes and other ACE while granting just the Desktop user's read.
key="$work/key-with-acl"
printf 'native existing ACL fixture\n' >"$key"
/bin/chmod -N "$key"
/bin/chmod 0440 "$key"
other_grant="group:$(id -gn) allow readattr"
/bin/chmod +a "$other_grant" "$key"
other_before=$(acl_entries "$key" | sed 's/^[[:space:]]*[0-9][0-9]*: //')
metadata_before=$(metadata "$key")
bytes_before=$(fingerprint "$key")
host_allow_user_read "$key"
acl_before=$(acl_entries "$key")
[ "$(printf '%s\n' "$acl_before" | wc -l | tr -d ' ')" = 2 ]
acl_entries "$key" | sed 's/^[[:space:]]*[0-9][0-9]*: //' | grep -Fx "$other_before" >/dev/null
host_allow_user_read "$key"
[ "$acl_before" = "$(acl_entries "$key")" ]
[ "$metadata_before" = "$(metadata "$key")" ]
[ "$bytes_before" = "$(fingerprint "$key")" ]
printf 'PANDBOX_INSTALLER_TEST_PASS:native-macos-acl-repeat\n'

# Optional operator acceptance: real Desktop direct bind of a numeric-owned
# fixture. The regular Mac CI case above needs no elevation or Docker.
if [ "${1:-}" = --desktop-bind ]; then
 unset -f sudo
 sudo -n true || { echo 'run sudo -v in this terminal first' >&2; exit 1; }
 image=${2:?pass an already-local Linux shell image ID}
 docker image inspect "$image" >/dev/null
 desktop_key="$work/desktop-key"
 cidfile="$work/desktop-container.id"
 fixture_name="pandbox-native-acl-$(basename "$work")"
 cleanup_desktop() {
  local receipt
  receipt=$(gtimeout 5s docker inspect --format '{{.Id}} {{index .Config.Labels "io.pandbox.native-acl-fixture"}}' "$fixture_name" 2>/dev/null) || receipt=
  if [ -n "$receipt" ] && [ "${receipt#* }" = "$fixture_name" ]; then
   gtimeout 10s docker rm -fv "${receipt%% *}" >/dev/null || echo 'fixture cleanup unconfirmed' >&2
  fi
  sudo -n /bin/rm -f "$desktop_key"
  cleanup
 }
 trap cleanup_desktop EXIT
 printf 'synthetic Desktop ACL fixture\n' >"$desktop_key"
 bytes_before=$(fingerprint "$desktop_key")
 sudo -n /bin/chmod -N "$desktop_key"
 sudo -n chown 65532:65532 "$desktop_key"
 sudo -n /bin/chmod 0440 "$desktop_key"
 # Preserve an unrelated ACE, without granting this host user data/metadata.
 sudo -n /bin/chmod +a 'group:everyone allow readextattr' "$desktop_key"
 other_before=$(sudo -n /bin/ls -le "$desktop_key" | sed -n '/^[[:space:]]*[0-9][0-9]*: /p' | sed 's/^[[:space:]]*[0-9][0-9]*: //')
 bind_create() {
  rm -f "$cidfile"
  gtimeout --signal=TERM --kill-after=2s 15s docker create --pull=never --cidfile "$cidfile" \
    --name "$fixture_name" --label io.pandbox.native-acl-fixture="$fixture_name" --user 65532:65532 --network none \
    --memory 128m --cpus .25 --pids-limit 32 --read-only --entrypoint /bin/sh \
    --mount "type=bind,src=$desktop_key,dst=/fixture-key,readonly" "$image" -ceu \
    'test "$(id -u)" = 65532; test "$(cat /fixture-key)" = "synthetic Desktop ACL fixture"; if echo forbidden >>/fixture-key 2>/dev/null; then exit 1; fi'
 }
 if bind_create >"$work/bind-before.log" 2>&1; then
  echo 'negative control: direct bind succeeded before canonical ACL grant' >&2; exit 1
 fi
 for attempt in 1 2; do
  host_allow_user_read "$desktop_key"
  [ "$(metadata "$desktop_key")" = 65532:65532:440 ]
  [ "$bytes_before" = "$(fingerprint "$desktop_key")" ]
  acl_entries "$desktop_key" | sed 's/^[[:space:]]*[0-9][0-9]*: //' | grep -Fx "$other_before" >/dev/null
  if [ "$attempt" = 1 ]; then acl_before=$(acl_entries "$desktop_key"); else [ "$acl_before" = "$(acl_entries "$desktop_key")" ]; fi
  if (printf forbidden >>"$desktop_key") 2>/dev/null; then echo 'host write unexpectedly allowed' >&2; exit 1; fi
  bind_create >"$work/bind-after.log" 2>&1
  gtimeout --signal=TERM --kill-after=2s 15s docker start --attach "$(cat "$cidfile")"
  [ "$(docker inspect --format '{{.State.ExitCode}}' "$(cat "$cidfile")")" = 0 ]
  gtimeout 10s docker rm -fv "$(cat "$cidfile")" >/dev/null
  rm -f "$cidfile"
 done
 printf 'PANDBOX_INSTALLER_TEST_PASS:native-desktop-owned-key-direct-bind-repeat\n'
fi
