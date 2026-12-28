#!/bin/bash
set -eu
ROOT_DIR=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
INSTALLER="$ROOT_DIR/deploy/install.sh"
OUTPUT=$(mktemp); CONFIG=$(mktemp); TEST_BIN=$(mktemp -d);chmod 0600 "$CONFIG"
trap 'rm -f "$OUTPUT" "$CONFIG"; rm -rf "$TEST_BIN"' EXIT
printf '#!/bin/sh\nexit 99\n' >"$TEST_BIN/docker"
printf '#!/bin/sh\nexit 0\n' >"$TEST_BIN/ss"
chmod 0755 "$TEST_BIN/docker" "$TEST_BIN/ss"
PATH="$TEST_BIN:$PATH"; export PATH
installer(){ env -i PATH="$PATH" HOME="$HOME" "$INSTALLER" "$@"; }
installer --help 2>&1 | grep -F -- '--config-file PATH' >/dev/null
grep -F -- 'curl -q -fsSL --proto "=https" --proto-redir "=https"' "$ROOT_DIR/deploy/README.md" >/dev/null
if installer >"$OUTPUT" 2>&1; then echo 'missing config accepted' >&2;exit 1;fi
grep -F -- '--config-file is required' "$OUTPUT" >/dev/null
for input in '{"unknown":true}' '{"mongo":{"mode":"external"}}' '{"port":"8080"}';do
 printf '%s\n' "$input" >"$CONFIG"
 if installer --config-file "$CONFIG" >"$OUTPUT" 2>&1;then echo 'invalid config accepted' >&2;exit 1;fi
 grep -F 'unsupported fields or invalid types' "$OUTPUT" >/dev/null
done
# Exercise the actual argument/config parser as non-root, even on a root CI
# shell. Successful validation must stop at the privilege check before Docker.
printf '#!/bin/sh\nprintf "1000\\n"\n' >"$TEST_BIN/id"; chmod 0755 "$TEST_BIN/id"
# The previous example contained an empty cache field. Canonical retired
# values remain valid when an operator repeats the old command.
for fields in '{"workspace_build_cache":""}' '{"workspace_build_cache":"","execution_output_storage_limit_bytes":1073741824}'; do
 jq --argjson retired "$fields" '. + $retired' "$ROOT_DIR/deploy/config.example.json" >"$CONFIG"
 if installer --config-file "$CONFIG" >"$OUTPUT" 2>&1; then echo 'non-root install accepted'; exit 1; fi
 grep -F 'run the installer as root' "$OUTPUT" >/dev/null
done
jq '.project_name="pandbox__test--1"' "$ROOT_DIR/deploy/config.example.json" >"$CONFIG"
if installer --config-file "$CONFIG" >"$OUTPUT" 2>&1; then echo 'non-root install accepted'; exit 1; fi
grep -F 'run the installer as root' "$OUTPUT" >/dev/null
for project in _pandbox pandbox_ pandbox-_test pandbox___test $'pandbox\nunsafe'; do
 jq --arg project "$project" '.project_name=$project' "$ROOT_DIR/deploy/config.example.json" >"$CONFIG"
 if installer --config-file "$CONFIG" >"$OUTPUT" 2>&1; then echo 'invalid image repository prefix accepted' >&2; exit 1; fi
 grep -F 'Compose project name must use' "$OUTPUT" >/dev/null
done
for fields in '{"workspace_build_cache":"example.invalid/cache"}' '{"execution_output_storage_limit_bytes":8388608}'; do
 jq --argjson retired "$fields" '. + $retired' "$ROOT_DIR/deploy/config.example.json" >"$CONFIG"
 key=$(jq -r 'keys[0]' <<<"$fields")
 if installer --config-file "$CONFIG" >"$OUTPUT" 2>&1; then echo 'non-canonical retired setting accepted'; exit 1; fi
 grep -F "$key is retired" "$OUTPUT" >/dev/null
done
for mode in absent edge managed; do
 for scheme in http https; do
  jq --arg mode "$mode" --arg scheme "$scheme" '.public_url=($scheme+"://new.example.test:8080") | if $mode=="absent" then del(.tls_mode) else .tls_mode=$mode end' "$ROOT_DIR/deploy/config.example.json" >"$CONFIG"
  if env -i PATH="$TEST_BIN:$PATH" HOME="$HOME" "$INSTALLER" --config-file "$CONFIG" >"$OUTPUT" 2>&1; then echo 'non-root install accepted';exit 1;fi
  if [ "$mode" = managed ]; then
   expected='managed TLS requires a private prepared release'
  else
   expected='run the installer as root'
  fi
  grep -F "$expected" "$OUTPUT" >/dev/null
 done
done
for mode in 'null' 'false' '"external"' '7'; do
 jq --argjson mode "$mode" '.tls_mode=$mode' "$ROOT_DIR/deploy/config.example.json" >"$CONFIG"
 if installer --config-file "$CONFIG" >"$OUTPUT" 2>&1;then echo 'invalid TLS mode accepted';exit 1;fi
 grep -F 'tls_mode must be edge or managed' "$OUTPUT" >/dev/null
done
cp "$ROOT_DIR/deploy/config.example.json" "$CONFIG";chmod 0600 "$CONFIG"
for ambient in COMPOSE_FILE COMPOSE_PROFILES DOCKER_HOST PANDBOX_MONGO_URI PANDBOX_APP_IMAGE;do
 if env -i PATH="$PATH" HOME="$HOME" "$ambient=untrusted" "$INSTALLER" --config-file "$CONFIG" >"$OUTPUT" 2>&1;then echo 'ambient override accepted' >&2;exit 1;fi
 grep -F "ambiguous ambient deployment input: $ambient" "$OUTPUT" >/dev/null
done
. "$ROOT_DIR/deploy/release-assets.sh"
first=$(pandbox_release_assets_digest "$ROOT_DIR")
bundle=$(mktemp -d)
while IFS= read -r asset; do mkdir -p "$bundle/$(dirname "$asset")"; cp "$ROOT_DIR/$asset" "$bundle/$asset"; done <"$ROOT_DIR/deploy/assets.list"
[ "$first" = "$(pandbox_release_assets_digest "$bundle")" ] || { echo 'asset identity depends on checkout path';exit 1; }
printf '\n# mixed release\n' >>"$bundle/deploy/compose.yaml"
[ "$first" != "$(pandbox_release_assets_digest "$bundle")" ] || { echo 'mixed release accepted';exit 1; }
cp "$ROOT_DIR/deploy/compose.yaml" "$bundle/deploy/compose.yaml"
printf '\n# mixed host policy\n' >>"$bundle/deploy/host-adapter.sh"
[ "$first" != "$(pandbox_release_assets_digest "$bundle")" ] || { echo 'mixed host helper accepted';exit 1; }
rm -rf "$bundle"
printf 'PANDBOX_INSTALLER_TEST_PASS:config-contract\nPANDBOX_INSTALLER_TEST_PASS:argument-contract\n'
# Source the real status writer in isolation: progress must not overwrite the
# bootstrap JSON awaiting interpretation, or its specific failure message.
status_functions="$TEST_BIN/status-functions"
sed -n '/^record_install_status() {$/,/^valid_port() /p' "$INSTALLER" | sed '$d' >"$status_functions"
sed -n '/^atomic_write() /p' "$INSTALLER" >>"$status_functions"
(
 . "$status_functions"
 STATE_DIR="$TEST_BIN"; INSTALL_STATE_OWNED=1
 status='{"setup_state":"active"}'
 message='original bootstrap message'
 set_stage owner_bootstrap
 [ "$status" = '{"setup_state":"active"}' ]
 [ "$message" = 'original bootstrap message' ]
 jq -e '.stage=="owner_bootstrap" and .status=="running"' "$STATE_DIR/install-status.json" >/dev/null
 record_install_status failed 'a "quoted" reason with \ path'
 [ "$status" = '{"setup_state":"active"}' ]
 jq -e '.status=="failed" and .message=="a \"quoted\" reason with \\ path"' "$STATE_DIR/install-status.json" >/dev/null
)
printf 'PANDBOX_INSTALLER_TEST_PASS:status-isolation-contract\n'
# Apply progress may fail or be interrupted after secrets have been checked.
# Durable bootstrap progress must survive that repair, so a later apply does
# not mistake the same completed installation for a new cold allocation.
sed -n '/^record_secrets_ready() {$/,/^}$/p' "$INSTALLER" >"$TEST_BIN/secrets-progress"
(
 . "$TEST_BIN/secrets-progress"
 write_manifest_env() { printf '%s\n' "$INSTALL_STAGE" >"$TEST_BIN/progress-env"; }
 write_manifest_json() { printf '%s\n' "$INSTALL_STAGE" >"$TEST_BIN/progress-json"; write_manifest_env; }
 for previous in intent secrets_ready owner_created complete; do
  INSTALL_STAGE=$previous
  record_secrets_ready
  case $previous in intent) expected=secrets_ready;; *) expected=$previous;; esac
  [ "$(cat "$TEST_BIN/progress-env")" = "$expected" ]
  [ "$(cat "$TEST_BIN/progress-json")" = "$expected" ]
 done
)
printf 'PANDBOX_INSTALLER_TEST_PASS:durable-bootstrap-progress\n'
# The handlers restart slice owners stopped for a slice change. Load the
# installer's own empty owner list, closed window and restore function, so an
# interruption outside that window restarts nothing.
sed -n '/^slice_owners=$/,/^}$/p' "$INSTALLER" >>"$status_functions"
grep -Fx 'slice_window=0' "$status_functions" >/dev/null
grep -Fx 'restore_slice_owners() {' "$status_functions" >/dev/null
sed -n '/^finish_install() {$/,/^}$/p' "$INSTALLER" >>"$status_functions"
sed -n '/^interrupt_install() {$/,/^}$/p' "$INSTALLER" >>"$status_functions"
if (
 . "$status_functions"
 STATE_DIR="$TEST_BIN"; INSTALL_STATE_OWNED=1; INSTALL_FAILURE_RECORDED=0
 CURRENT_STAGE=component_build
 stop_source_build() { printf 'stopped\n' >>"$TEST_BIN/source-stop"; }
 cleanup_source() { printf 'cleaned\n' >>"$TEST_BIN/source-cleanup"; }
 trap finish_install EXIT
 interrupt_install
); then echo 'interrupted source install reported success';exit 1;else interrupted_status=$?;fi
[ "$interrupted_status" = 130 ]
[ "$(wc -l <"$TEST_BIN/source-stop")" = 1 ]
[ "$(wc -l <"$TEST_BIN/source-cleanup")" = 1 ]
jq -e '.status=="interrupted" and .stage=="component_build" and .message=="installation interrupted"' "$TEST_BIN/install-status.json" >/dev/null
printf 'PANDBOX_INSTALLER_TEST_PASS:source-interruption-contract\n'
# Stage-synchronized real wrapper/handler scenarios have independent budgets
# and persist safe failure diagnostics before their temporary roots are removed.
bash "$ROOT_DIR/deploy/host-adapter_test.sh"
# A concurrent CI producer's active builder is not the installation's pinned
# Docker context. Query that context explicitly and consume the entire output.
sed -n '/^verify_local_builder() {$/,/^}$/p' "$INSTALLER" >"$TEST_BIN/builder-functions"
(
 . "$TEST_BIN/builder-functions"
 PINNED_DOCKER_CONTEXT=fixture-context
 fail() { printf '%s\n' "$*" >&2; exit 1; }
 docker() {
  [ "$*" = 'buildx inspect fixture-context' ] || return 9
  printf 'Name: fixture-context\nDriver: docker\n'
  for row in $(seq 1 2000); do printf 'Platform %s\n' "$row"; done
 }
 verify_local_builder
 [ "$BUILDX_BUILDER" = fixture-context ]
 docker() { printf 'Driver: docker-container\n'; }
 if (verify_local_builder) >"$OUTPUT" 2>&1; then echo 'wrong Buildx driver accepted'; exit 1; fi
 grep -F 'observed: docker-container' "$OUTPUT" >/dev/null
)
printf 'PANDBOX_INSTALLER_TEST_PASS:pinned-buildx-context-contract\n'
# Authenticate the public wire fixtures independently of the Docker provider.
python3 -B -m unittest discover -s "$ROOT_DIR/deploy" -p 'public_*_test.py'
printf 'PANDBOX_INSTALLER_TEST_PASS:signed-public-release-fixtures\n'
# Actual PTY descriptor plus archive/prepared/order regression provider.
python3 "$ROOT_DIR/deploy/install-parallel_test.py"
# One allocated CPU cannot serve two full installer fixtures plus the other
# contracts within their existing per-command deadline. Keep every case, but
# parallelize this CPU-heavy mock family only when its budget supports it.
if [ "${PANDBOX_CI_CONTAINER_CPUS:-2}" = 1 ]; then
 python3 "$ROOT_DIR/deploy/install-preflight_test.py"
else
 python3 "$ROOT_DIR/deploy/install-preflight_test.py" --parallel
fi
printf 'PANDBOX_INSTALLER_TEST_PASS:early-preflight-and-pty-contracts\n'
# Timeout/cancellation of the Compose client must stop its exact helper workload.
sed -n '/^machine_run() {$/,/^}$/p' "$INSTALLER" >"$TEST_BIN/helper-functions"
(
 . "$TEST_BIN/helper-functions"
 cleanup_docker() { docker "$@"; }
 helper_sequence=0; PROJECT_NAME=helper-fixture; INSTALL_ATTEMPT_ID=abc; STATE_DIR=/fixture/state
 fail() { printf '%s\n' "$*" >&2; exit 1; }
 compose() { printf '%s\n' "$*" >"$TEST_BIN/helper-call"; return 124; }
 docker() {
  case "$1:$2" in
   container:inspect) printf 'true helper-fixture /fixture/state abc\n';;
   container:rm) printf '%s\n' "$*" >>"$TEST_BIN/helper-delete";;
   *) return 9;;
  esac
 }
 if machine_run --entrypoint docker tool-worker info; then echo 'timed-out helper accepted'; exit 1; else result=$?; fi
 [ "$result" = 124 ]
 grep -F -- 'run --rm -T --interactive=false --name helper-fixture-helper-abc-1 --no-deps' "$TEST_BIN/helper-call" >/dev/null
 grep -Fx 'container rm -f -v helper-fixture-helper-abc-1' "$TEST_BIN/helper-delete" >/dev/null
 rm "$TEST_BIN/helper-delete"
 docker() { printf 'true neighbor /other/state different-fence\n'; }
 if (machine_run --entrypoint docker tool-worker info) >"$OUTPUT" 2>&1; then echo 'foreign helper cleanup accepted'; exit 1; fi
 grep -F 'helper ownership mismatch' "$OUTPUT" >/dev/null
 [ ! -f "$TEST_BIN/helper-delete" ]
)
printf 'PANDBOX_INSTALLER_TEST_PASS:exact-helper-workload-stop\n'
