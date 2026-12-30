#!/bin/bash
set -euo pipefail

# Prepared updates never enter bootstrap, source compilation or host repair.
case "${1:-}" in
 --update|--abandon-rollback|--capture-settings|--record-settings|--discover-state)
  exec python3 -B "$(dirname -- "$0")/prepared-update.py" "$@" ;;
esac

PROGRAM=${0##*/}
# Ambient deployment inputs must never choose a second graph or endpoint.
for ambient in $(env | sed -n 's/^\(COMPOSE_[A-Z_]*\|DOCKER_HOST\|PANDBOX_[A-Z_]*\)=.*/\1/p'); do
 case $ambient in PANDBOX_RESOURCE_MANAGED|PANDBOX_RESOURCE_SCOPE|PANDBOX_RESOURCE_OWNER|PANDBOX_RESOURCE_FENCE|PANDBOX_RESOURCE_LABELS) ;;
 *) printf '%s: ambiguous ambient deployment input: %s\n' "$PROGRAM" "$ambient" >&2; exit 2;; esac
done
ROOT_DIR=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
COMPOSE_FILE="$ROOT_DIR/deploy/compose.yaml"
. "$ROOT_DIR/deploy/host-adapter.sh"
STATE_DIR=/var/lib/pandbox
PROJECT_NAME=pandbox
OUTPUT=human
USERNAME=
DOMAIN=
LOCAL=0
PORT=8080
LOCK_FD=9
CONFIG_FILE=
COMPONENT_MANIFEST=
PUBLIC_RELEASE_DIR=
SOURCE_BUILDER=
SOURCE_URL=
SOURCE_VERSION=
HTTPS_MODE=edge
PRIVATE_GATEWAY=0
GRAYLOG_ADDR=
GRAYLOG_ENV=
GRAYLOG_TRANSPORT=udp
GRAYLOG_ENDPOINT=
GRAYLOG_OUTBOX_DIR=
PANDBOX_LOG_LEVEL=info
export PANDBOX_LOG_LEVEL GRAYLOG_ADDR GRAYLOG_ENV GRAYLOG_TRANSPORT GRAYLOG_ENDPOINT GRAYLOG_OUTBOX_DIR
PANDBOX_CONFIG_BIND=
CURRENT_STAGE=preflight
INSTALL_STATE_OWNED=0
INSTALL_FAILURE_RECORDED=0
INSTALL_DEADLINE=$(( $(date +%s) + 720 ))
INSTALL_WORK_DEADLINE=$((INSTALL_DEADLINE - 20))

usage() {
	cat >&2 <<EOF
Usage:
  ./deploy/install.sh --config-file PATH [--component-manifest PATH] [--output human|json]
  ./deploy/install.sh --update --state-dir PATH --component-manifest installer.env [--output json]
  ./deploy/install.sh --abandon-rollback --state-dir PATH [--output json]
  ./deploy/install.sh --capture-settings --state-dir PATH [--config-file ORIGINAL]

Options:
  --config-file PATH     Strict protected JSON user configuration (required)
  --output human|json    Final stdout format (default: human)
  --component-manifest PATH
                         Verified prepared component images (source install builds when omitted)
  --source-builder NAME  Existing local docker-container builder for source compilation
  --source-url URL       Explicit HTTPS source identity for a source build
  --source-version NAME  Explicit version for a source build (default: Git SHA)
EOF
}

record_install_status() {
	[ "$INSTALL_STATE_OWNED" = 1 ] && [ -d "$STATE_DIR" ] || return 0
	local status=$1 message=$2 safe_message
	safe_message=$(printf '%.2048s' "$message" | tr '\r\n' '  ')
	jq -cn --arg status "$status" --arg stage "$CURRENT_STAGE" --arg message "$safe_message" --arg updated "$(date -u +%Y-%m-%dT%H:%M:%SZ)" --arg reason "${INSTALL_REASON_CODE:-}" --arg engine "${SELECTED_ENGINE_ID:-}" --arg logging_mode "${LOGGING_MODE:-stdout_only}" --arg logging_delivery "${LOGGING_DELIVERY:-not_configured}" --arg logging_environment "${GRAYLOG_ENV:-}" '{logging_mode:$logging_mode,logging_delivery:$logging_delivery,logging_environment:$logging_environment,status:$status,stage:$stage,message:$message,updated_at:$updated,reason_code:(if $reason=="" then null else $reason end),engine_id:$engine}' | atomic_write "$STATE_DIR/install-status.json" 0600
}
set_stage() { CURRENT_STAGE=$1; record_install_status running "$CURRENT_STAGE"; }
fail() { message=$*; INSTALL_REASON_CODE=${INSTALL_REASON_CODE:-${CURRENT_STAGE}_failed}; if [ "$OUTPUT" = json ] && [ "$INSTALL_STATE_OWNED" = 0 ] && command -v jq >/dev/null; then jq -cn --arg stage "$CURRENT_STAGE" --arg reason "$INSTALL_REASON_CODE" --arg message "$message" '{status:"failed",stage:$stage,reason_code:$reason,message:$message}' >&2; fi; record_install_status failed "$message" || true; INSTALL_FAILURE_RECORDED=1; printf '%s: %s\n' "$PROGRAM" "$message" >&2; exit 1; }
progress() { printf '[pandbox install] %s\n' "$*" >&2; }
require() { command -v "$1" >/dev/null 2>&1 || fail "required command is missing: $1"; }
valid_port() { case $1 in ''|*[!0-9]*) return 1;; esac; [ "$1" -ge 1 ] && [ "$1" -le 65535 ]; }
verify_local_builder() {
 local snapshot driver
 if [ -n "${SOURCE_BUILDER:-}" ]; then
  case $SOURCE_BUILDER in *[!A-Za-z0-9_.-]*) fail "invalid source builder name";; esac
  # Native inspect has no --format flag; JSON ls emits one builder per line.
  snapshot=$(docker buildx ls --format json) || fail "source builder unavailable"
  printf '%s\n' "$snapshot" | jq -se --arg builder "$SOURCE_BUILDER" --arg context "$PINNED_DOCKER_CONTEXT" --arg endpoint "$engine_host" \
   'map(select(.Name==$builder)) | length==1 and (.[0] | (.Err==null or .Err=="") and .Driver=="docker-container" and (.Nodes|length)==1 and (.Nodes[0].Endpoint==$context or .Nodes[0].Endpoint==$endpoint))' >/dev/null || fail "source builder must target the selected local Docker context"
  export BUILDX_BUILDER="$SOURCE_BUILDER"
  return
 fi
 snapshot=$(docker buildx inspect "$PINNED_DOCKER_CONTEXT" 2>&1) || fail "cannot inspect the selected context's Buildx builder: $snapshot"
 driver=$(printf '%s\n' "$snapshot" | sed -n 's/^Driver:[[:space:]]*//p')
 [ "$driver" = docker ] || fail "the selected context's Buildx builder must use the docker driver (observed: $driver)"
 # Pin this process, without changing the host's active builder or CI builder.
 export BUILDX_BUILDER="$PINNED_DOCKER_CONTEXT"
}
valid_public_url() {
	printf '%s\n' "$1" | grep -Eq '^https?://[A-Za-z0-9.-]+(:[0-9]{1,5})?$' || return 1
	url_port=$(printf '%s' "$1" | sed -nE 's#^https?://[^:]+:([0-9]+)$#\1#p')
	[ -z "$url_port" ] || valid_port "$url_port"
}
atomic_write() { local destination=$1 mode=$2 temporary; temporary=$(mktemp "${destination}.tmp.XXXXXX") || return; if ! cat >"$temporary" || ! chmod "$mode" "$temporary" || ! mv -f "$temporary" "$destination"; then rm -f "$temporary"; return 1; fi; }
# JSON is authoritative; env is a derived compatibility-free shell projection.
write_manifest_env() {
 jq -r 'to_entries[] | "\(.key|ascii_upcase)=\(.value|tostring)"' "$MANIFEST_JSON" | atomic_write "$MANIFEST_ENV" 0600
}
write_manifest_json() {
 jq -cn --arg attempt "$INSTALL_ATTEMPT_ID" --arg stage "$INSTALL_STAGE" --arg username "$USERNAME" --arg mode "$MODE" --arg url "$URL" --arg project "$PROJECT_NAME" --arg engine "$SELECTED_ENGINE_ID" --arg context "$PINNED_DOCKER_CONTEXT" --arg platform "$TOOL_PLATFORM" --arg state "$STATE_DIR" --argjson issued "$BOOTSTRAP_ISSUED" --argjson generation "$BOOTSTRAP_GENERATION" --arg handoff "$HANDOFF_STATE" --arg installation "$INSTALLATION_ID" --arg logging_mode "${LOGGING_MODE:-stdout_only}" --arg logging_delivery "${LOGGING_DELIVERY:-not_configured}" --arg logging_environment "${GRAYLOG_ENV:-}" '{logging_mode:$logging_mode,logging_delivery:$logging_delivery,logging_environment:$logging_environment,manifest_version:4,install_attempt_id:$attempt,install_stage:$stage,username:$username,mode:$mode,url:$url,project_name:$project,engine_id:$engine,docker_context:$context,platform:$platform,state_dir:$state,bootstrap_issued:$issued,bootstrap_generation:$generation,handoff_state:$handoff,installation_id:$installation}' | atomic_write "$MANIFEST_JSON" 0600
 write_manifest_env
}
read_manifest() {
 [ -f "$MANIFEST_JSON" ] || fail "unsupported experimental installation state; use a separate fresh V1 project/state, no migration or automatic wipe"
 [ ! -L "$MANIFEST_JSON" ] && [ "$(host_stat %a "$MANIFEST_JSON")" = 600 ] && [ "$(host_stat %u "$MANIFEST_JSON")" = "$(id -u)" ] || fail "installation manifest is not a protected owner file"
 jq -e 'type=="object" and .manifest_version==4 and ((keys-["logging_mode","logging_delivery","logging_environment","manifest_version","install_attempt_id","install_stage","username","mode","url","project_name","engine_id","docker_context","platform","state_dir","bootstrap_issued","bootstrap_generation","handoff_state","installation_id"])|length==0) and ([.username,.project_name,.engine_id,.docker_context,.platform,.state_dir,.url,.mode,.installation_id]|all(type=="string")) and (.install_attempt_id|type=="string" and test("^[0-9a-f]{32}$")) and (.install_stage|IN("intent","secrets_ready","owner_created","complete")) and (.bootstrap_issued|IN(0,1)) and (.bootstrap_generation|type=="number" and .==floor and .>=0) and (.handoff_state|IN("unissued","prepared","handed_off","external"))' "$MANIFEST_JSON" >/dev/null || fail "unsupported or invalid installation state; use a separate fresh V1 project/state, no migration or automatic wipe"
 [ "$(jq -r .engine_id "$MANIFEST_JSON")" = "$SELECTED_ENGINE_ID" ] && [ "$(jq -r .docker_context "$MANIFEST_JSON")" = "$PINNED_DOCKER_CONTEXT" ] && [ "$(jq -r .platform "$MANIFEST_JSON")" = "$TOOL_PLATFORM" ] && [ "$(jq -r .state_dir "$MANIFEST_JSON")" = "$STATE_DIR" ] || fail "installation belongs to another Engine/context/platform/state path"
 [ "$(jq -r .username "$MANIFEST_JSON")" = "$REQUESTED_USERNAME" ] && [ "$(jq -r .project_name "$MANIFEST_JSON")" = "$REQUESTED_PROJECT" ] || fail "installation belongs to a different owner/project"
 INSTALL_ATTEMPT_ID=$(jq -r .install_attempt_id "$MANIFEST_JSON")
 INSTALL_STAGE=$(jq -r .install_stage "$MANIFEST_JSON")
 BOOTSTRAP_ISSUED=$(jq -r .bootstrap_issued "$MANIFEST_JSON")
 BOOTSTRAP_GENERATION=$(jq -r .bootstrap_generation "$MANIFEST_JSON")
 HANDOFF_STATE=$(jq -r .handoff_state "$MANIFEST_JSON")
 INSTALLATION_ID=$(jq -r .installation_id "$MANIFEST_JSON")
}

record_secrets_ready() {
	# This manifest records durable bootstrap progress. Current apply progress
	# is recorded separately in install-status.json. Repairing existing secrets
	# must not turn a completed installation back into a fresh allocation.
	case $INSTALL_STAGE in intent) INSTALL_STAGE=secrets_ready;; esac
	write_manifest_json
}


while [ "$#" -gt 0 ]; do
	case $1 in
		--output) [ "$#" -ge 2 ] || { usage; exit 2; }; OUTPUT=$2; shift 2;;
		--config-file) [ "$#" -ge 2 ] || { usage; exit 2; }; CONFIG_FILE=$2; shift 2;;
		--component-manifest) [ "$#" -ge 2 ] || { usage; exit 2; }; COMPONENT_MANIFEST=$2; shift 2;;
		--public-release-dir) [ "$#" -ge 2 ] && [ -n "$2" ] || { usage; exit 2; }; PUBLIC_RELEASE_DIR=$2; shift 2;;
		--source-builder) [ "$#" -ge 2 ] || { usage; exit 2; }; SOURCE_BUILDER=$2; shift 2;;
		--source-url) [ "$#" -ge 2 ] || { usage; exit 2; }; SOURCE_URL=$2; shift 2;;
		--source-version) [ "$#" -ge 2 ] || { usage; exit 2; }; SOURCE_VERSION=$2; shift 2;;
		--help|-h) usage; exit 0;;
		*) usage; fail "unknown argument: $1";;
	esac
done

[ -n "$CONFIG_FILE" ] || fail "--config-file is required"
[ -z "$COMPONENT_MANIFEST" ] || [ -z "$SOURCE_URL$SOURCE_VERSION" ] || fail "source identity options require a source build"
case "$SOURCE_URL$SOURCE_VERSION" in *[[:space:]]*) fail "invalid source identity";; esac
[ -z "$SOURCE_URL" ] || printf '%s' "$SOURCE_URL" | grep -Eq '^https://[A-Za-z0-9.-]+(/[A-Za-z0-9._-]+)+$' || fail "invalid source URL"
[ -z "$SOURCE_VERSION" ] || printf '%s' "$SOURCE_VERSION" | grep -Eq '^[A-Za-z0-9][A-Za-z0-9_.+-]{0,127}$' || fail "invalid source version"
host_prerequisites
if [ -n "$CONFIG_FILE" ]; then
	require jq
	[ -f "$CONFIG_FILE" ] || fail "config file does not exist: $CONFIG_FILE"
	[ "$(host_stat %a "$CONFIG_FILE")" = 600 ] || fail "config file permissions must be 0600"
	jq -e 'type == "object" and ((keys - ["project_name","state_dir","public_url","bind_address","port","bootstrap_owner","tls_mode","logging","docker_config_dir","workspace_build_cache","execution_output_storage_limit_bytes"])|length == 0) and (.project_name|type=="string") and (.state_dir|type=="string") and (.public_url|type=="string") and (.bootstrap_owner|type=="string") and (.port|type=="number" and .==floor and .>=1 and .<=65535) and (.bind_address|type=="string")' "$CONFIG_FILE" >/dev/null || fail "config file contains unsupported fields or invalid types"
	# Accept the old canonical fields on a repeat invocation. They do not
	# supply runtime settings or influence a new installation.
	jq -e '(has("workspace_build_cache")|not) or (.workspace_build_cache == "")' "$CONFIG_FILE" >/dev/null ||
		fail "workspace_build_cache is retired; only the previous empty value is accepted"
	jq -e '(has("execution_output_storage_limit_bytes")|not) or (.execution_output_storage_limit_bytes == 1073741824)' "$CONFIG_FILE" >/dev/null ||
		fail "execution_output_storage_limit_bytes is retired from installation config; only the previous 1 GiB default is accepted"
	jq -e 'has("tls_mode")|not' "$CONFIG_FILE" >/dev/null || jq -e '.tls_mode == "edge" or .tls_mode == "managed"' "$CONFIG_FILE" >/dev/null || fail "tls_mode must be edge or managed"
	jq -e '(.logging // {}) | type=="object" and ((keys-["graylog_addr","environment","level","transport","endpoint"])|length==0) and ((.graylog_addr // "")|type=="string" and length<=255) and ((.level // "info")|type=="string" and IN("debug","info","warn","error")) and ((.transport // "udp")|type=="string") and ((.endpoint // "")|type=="string" and length<=2048) and ((.environment // "")|type=="string" and test("^[A-Za-z0-9_.-]{0,64}$"))' "$CONFIG_FILE" >/dev/null || fail "invalid logging configuration"
	jq -e '((.docker_config_dir // "")|type=="string" and test("^$|^/[A-Za-z0-9_./-]+$"))' "$CONFIG_FILE" >/dev/null || fail "invalid Docker configuration directory"
	PANDBOX_WORKER_DOCKER_CONFIG_DIR=$(jq -r '.docker_config_dir // ""' "$CONFIG_FILE")
	if [ -n "$PANDBOX_WORKER_DOCKER_CONFIG_DIR" ]; then
	 [ -d "$PANDBOX_WORKER_DOCKER_CONFIG_DIR" ] && [ -f "$PANDBOX_WORKER_DOCKER_CONFIG_DIR/config.json" ] || fail "docker_config_dir must contain the operator's Docker config.json"
	 PANDBOX_WORKER_DOCKER_CONFIG_DIR=$(cd -- "$PANDBOX_WORKER_DOCKER_CONFIG_DIR" && pwd -P) || fail "cannot resolve docker_config_dir"
	 jq -e 'type=="object"' "$PANDBOX_WORKER_DOCKER_CONFIG_DIR/config.json" >/dev/null || fail "invalid Docker configuration"
	fi
	# Registry credentials remain an external read-only input, never image or
	# installation-state content. An empty directory supports public caches.
	GRAYLOG_ADDR=$(jq -r '.logging.graylog_addr // ""' "$CONFIG_FILE")
	GRAYLOG_ENV=$(jq -r '.logging.environment // ""' "$CONFIG_FILE")
 GRAYLOG_TRANSPORT=$(jq -r '.logging.transport // "udp"' "$CONFIG_FILE")
 GRAYLOG_ENDPOINT=$(jq -r '.logging.endpoint // ""' "$CONFIG_FILE")
 case "$GRAYLOG_TRANSPORT" in udp) [ -z "$GRAYLOG_ENDPOINT" ] || fail "logging.endpoint requires http transport";;http) printf '%s' "$GRAYLOG_ENDPOINT" | grep -Eq '^https?://[A-Za-z0-9.:-]+(/[A-Za-z0-9._/-]*)?$' || fail "logging.endpoint requires an HTTP(S) endpoint without credentials or query";;*) fail "logging.transport must be udp or http";;esac
	PANDBOX_LOG_LEVEL=$(jq -r '.logging.level // "info"' "$CONFIG_FILE")
	if [ -n "$GRAYLOG_ADDR" ]; then
	 printf '%s' "$GRAYLOG_ADDR" | grep -Eq '^([A-Za-z0-9.-]+|\[[0-9a-fA-F:]+\]):[0-9]{1,5}$' && valid_port "${GRAYLOG_ADDR##*:}" || fail "logging.graylog_addr must be host:port"
	fi
 config_value() { jq -er "$1 // empty" "$CONFIG_FILE" 2>/dev/null || true; }
	value=$(config_value '.project_name'); [ -z "$value" ] || PROJECT_NAME=$value
	value=$(config_value '.state_dir'); [ -z "$value" ] || STATE_DIR=$value
	value=$(config_value '.bind_address'); [ -z "$value" ] || PANDBOX_CONFIG_BIND=$value
	value=$(config_value '.port'); [ -z "$value" ] || PORT=$value
	value=$(config_value '.public_url'); if [ -n "$value" ]; then URL=$value; valid_public_url "$URL" || fail "public_url must be an http or https origin without credentials, path, query, or fragment"; case $URL in https://*) DOMAIN=$(printf '%s' "$URL" | sed 's#^https://##; s/:.*//'); LOCAL=0;; http://*) LOCAL=1;; esac; fi
	USERNAME=$(config_value '.bootstrap_owner')
	value=$(config_value '.tls_mode'); [ -z "$value" ] || HTTPS_MODE=$value
fi
export PANDBOX_LOG_LEVEL

# Only a private prepared graph can support installer-managed TLS.
if [ -n "$COMPONENT_MANIFEST" ] && [ -z "$PUBLIC_RELEASE_DIR" ] && grep -Fxq '  public-gateway:' "$COMPOSE_FILE"; then
 PRIVATE_GATEWAY=1
fi
if [ "$PRIVATE_GATEWAY" -eq 0 ] && [ "$HTTPS_MODE" = managed ]; then
 INSTALL_REASON_CODE=managed_tls_unsupported
 fail "managed TLS requires a private prepared release; configure operator-managed HTTPS ingress instead"
fi

[ "$LOCAL" -eq 0 ] || [ "$HTTPS_MODE" = edge ] || fail "managed TLS requires an https public_url"

[ -n "$USERNAME" ] || fail "bootstrap_owner is required"
case $STATE_DIR in /*) ;; *) fail "state_dir must be absolute";; esac
case $STATE_DIR in *[!A-Za-z0-9_./-]*) fail "state_dir contains unsupported manifest characters";; esac
case $PANDBOX_CONFIG_BIND in *[!0-9.:a-fA-F]*|'') fail "bind_address must be an IP address";; esac
case $USERNAME in *[!A-Za-z0-9._-]*|'') fail "username contains unsupported characters";; esac
[ "${#USERNAME}" -ge 3 ] && [ "${#USERNAME}" -le 64 ] || fail "username must contain 3 to 64 characters"
# The Compose project also prefixes the local Docker image repositories.
[[ "$PROJECT_NAME" != *$'\n'* ]] && printf '%s\n' "$PROJECT_NAME" | LC_ALL=C grep -Eq '^[a-z0-9]+((-+|_{1,2})[a-z0-9]+)*$' \
 || fail "Compose project name must use lowercase letters or digits, separated by hyphens or up to two underscores"
[ "$OUTPUT" = human ] || [ "$OUTPUT" = json ] || fail "--output must be human or json"
valid_port "$PORT" || fail "--port must be between 1 and 65535"
if [ "$LOCAL" -eq 1 ]; then [ -z "$DOMAIN" ] || fail "--domain and --local are mutually exclusive"; else [ -n "$DOMAIN" ] || { usage; fail "either --domain or --local is required"; }; fi
case $DOMAIN in *[!A-Za-z0-9.-]*) fail "domain contains unsupported characters";; esac
host_requirements
public_state() {
 local action=$1; shift
 python3 -I "$PUBLIC_RELEASE_DIR/bootstrap.py" _state "$action" --release-dir "$PUBLIC_RELEASE_DIR" --state-dir "$STATE_DIR" "$@"
}
if [ -n "$PUBLIC_RELEASE_DIR" ]; then
 [ "$ROOT_DIR" = "$PUBLIC_RELEASE_DIR/release" ] && [ "$CONFIG_FILE" = "$PUBLIC_RELEASE_DIR/config.json" ] \
  && [ "$COMPONENT_MANIFEST" = "$ROOT_DIR/installer.env" ] && [ "$HTTPS_MODE" = edge ] \
  && [ -z "$SOURCE_BUILDER" ] || fail "public apply requires the exact prepared inputs from the release bootstrap"
 public_selection=$(public_state check) || fail "could not verify the signed public release for this state directory"
fi
REQUESTED_USERNAME=$USERNAME
REQUESTED_PROJECT=$PROJECT_NAME
REQUESTED_URL="$URL"
REQUESTED_MODE=public
[ "$LOCAL" -eq 1 ] && REQUESTED_MODE=local

[ -z "$COMPONENT_MANIFEST" ] || [ -f "$COMPONENT_MANIFEST" ] || fail "component manifest does not exist: $COMPONENT_MANIFEST"
PINNED_DOCKER_CONTEXT=$(command docker context show) || fail "Docker context unavailable"
case $PINNED_DOCKER_CONTEXT in *[!A-Za-z0-9_.-]*|'') fail "invalid Docker context";; esac
# Bound each provider call and keep the user's selected context even under sudo.
# The source build has its own bounded process-group runner below.
docker() {
 remaining=$((INSTALL_WORK_DEADLINE - $(date +%s))); [ "$remaining" -gt 0 ] || { INSTALL_REASON_CODE=installation_deadline_exceeded; fail "installation work deadline reached; cleanup reserve remains inside the 12 minute budget"; }
 case ${1:-} in pull|build) command "$TIMEOUT_BIN" --signal=TERM --kill-after=5s "${remaining}s" docker --context "$PINNED_DOCKER_CONTEXT" "$@";;
 *) command "$TIMEOUT_BIN" --signal=TERM --kill-after=5s "$((remaining < 120 ? remaining : 120))s" docker --context "$PINNED_DOCKER_CONTEXT" "$@";; esac
}
cleanup_docker() {
 local remaining=$((INSTALL_DEADLINE - $(date +%s) - 2))
 [ "$remaining" -gt 0 ] || return 124
 command "$TIMEOUT_BIN" --signal=TERM --kill-after=2s "$((remaining < 8 ? remaining : 8))s" docker --context "$PINNED_DOCKER_CONTEXT" "$@" </dev/null
}
docker compose version >/dev/null 2>&1 || fail "Docker Compose v2 is required"
docker buildx version >/dev/null 2>&1 || fail "Docker Buildx is required"
docker info >/dev/null 2>&1 || fail "the local Docker Engine is unavailable"
pool_overlay=
if [ "$INSTALL_HOST" = Darwin ]; then
 docker info --format '{{.OperatingSystem}}' | grep -F 'Docker Desktop' >/dev/null || fail "the selected Engine must be local Docker Desktop"
 pool_overlay=$(python3 -B "$ROOT_DIR/deploy/desktop_cpu.py") || fail "could not read physical Mac CPU count"
 [ -n "$pool_overlay" ] || fail "missing physical Mac CPU count"
fi
engine_host=$(docker context inspect --format '{{.Endpoints.docker.Host}}' 2>/dev/null || true)
case $engine_host in unix://*) ;; *) fail "installer supports only a local rootful Docker Engine";; esac
SELECTED_SERVER_VERSION=$(docker version --format '{{.Server.Version}}') || fail "Docker Server version unavailable"
SELECTED_ENGINE_ID=$(docker info --format '{{.ID}}') || fail "Docker Engine identity unavailable"
printf '%s' "$SELECTED_ENGINE_ID" | grep -Eq '^[A-Za-z0-9:-]{1,128}$' || fail "invalid Docker Engine identity"
[ "$(docker info --format '{{.CgroupVersion}}')" = 2 ] || fail "cgroup v2 is required"
engine_os=$(docker info --format '{{.OSType}}')
engine_arch=$(docker info --format '{{.Architecture}}')
[ "$engine_os" = linux ] || fail "the selected Docker Server must be Linux"
case $engine_arch in x86_64|amd64) TOOL_PLATFORM=linux/amd64; IMAGE_ARCH=amd64;; aarch64|arm64) TOOL_PLATFORM=linux/arm64; IMAGE_ARCH=arm64;; *) fail "unsupported Docker Server architecture: $engine_arch";; esac
if [ -n "$PUBLIC_RELEASE_DIR" ]; then
 jq -e --arg engine "$SELECTED_ENGINE_ID" --arg context "$PINNED_DOCKER_CONTEXT" --arg platform "$TOOL_PLATFORM" \
  '.engine_id == $engine and .context == $context and .platform == $platform' <<<"$public_selection" >/dev/null \
  || fail "verified release selection no longer matches the selected Engine/context/platform"
fi
if [ -z "$COMPONENT_MANIFEST" ]; then verify_local_builder; fi
# Reject experimental state before any state or Docker mutation.
if [ -e "$STATE_DIR/installation.env" ] || [ -e "$STATE_DIR/installation.json" ]; then
 MANIFEST_JSON="$STATE_DIR/installation.json"; MANIFEST_ENV="$STATE_DIR/installation.env"
 read_manifest
fi
set_stage source_identity
if [ -z "$COMPONENT_MANIFEST" ]; then
 GIT_ROOT=$ROOT_DIR
 while [ ! -e "$GIT_ROOT/.git" ]; do
  parent=$(dirname "$GIT_ROOT")
  [ "$parent" != "$GIT_ROOT" ] || { INSTALL_REASON_CODE=source_checkout_required; fail "source mode requires a complete Git checkout; use verified prepared release assets for an archive without .git"; }
  GIT_ROOT=$parent
 done
 SOURCE_SHA=$(git -c "safe.directory=$GIT_ROOT" -C "$ROOT_DIR" rev-parse --verify HEAD 2>/dev/null) || { INSTALL_REASON_CODE=source_identity_unavailable; fail "source HEAD is unavailable; use a complete Git checkout or verified prepared release"; }
 printf '%s' "$SOURCE_SHA" | grep -Eq '^[0-9a-f]{40}$' || { INSTALL_REASON_CODE=source_identity_invalid; fail "invalid source HEAD identity"; }
 SOURCE_URL=${SOURCE_URL:-unknown}
 SOURCE_VERSION=${SOURCE_VERSION:-$SOURCE_SHA}
 SOURCE_DATE_EPOCH=$(git -c "safe.directory=$GIT_ROOT" -C "$ROOT_DIR" show -s --format=%ct "$SOURCE_SHA") || { INSTALL_REASON_CODE=source_identity_unavailable; fail "cannot read source commit metadata"; }
 git -c "safe.directory=$GIT_ROOT" -C "$ROOT_DIR" cat-file -e "$SOURCE_SHA:$(git -c "safe.directory=$GIT_ROOT" -C "$ROOT_DIR" rev-parse --show-prefix)deploy/install.sh" 2>/dev/null || { INSTALL_REASON_CODE=source_identity_unavailable; fail "source commit does not contain the canonical installer"; }
fi
# Compose names are not ownership. Refuse a colliding legacy/foreign project
# before creating state, stopping its owners or replacing any dependency.
set_stage ownership
verify_existing_ownership() {
 kind=$1; ownership_template=$2; shift 2
 [ "$#" -gt 0 ] || return 0
 [ -f "$STATE_DIR/installation.json" ] || fail "Compose project belongs to an unowned installation; choose a distinct project_name/state_dir"
 [ ! -L "$STATE_DIR" ] && [ "$(host_stat %u "$STATE_DIR")" = "$(id -u)" ] || fail "existing installation state belongs to another owner"
 expected_attempt=$(jq -r .install_attempt_id "$STATE_DIR/installation.json")
 printf '%s' "$expected_attempt" | grep -Eq '^[0-9a-f]{32}$' || fail "existing state has no canonical ownership identity"
 for existing_resource in "$@"; do
  ownership=$(docker "$kind" inspect "$existing_resource" --format "$ownership_template") || fail "cannot verify existing deployment ownership"
  [ "$ownership" = "true $PROJECT_NAME $STATE_DIR $expected_attempt" ] || fail "Compose project contains foreign resources; nothing was stopped"
 done
}
existing_containers=$(docker ps -aq --filter "label=com.docker.compose.project=$PROJECT_NAME")
existing_networks=$(docker network ls -q --filter "label=com.docker.compose.project=$PROJECT_NAME")
existing_volumes=$(docker volume ls -q --filter "label=com.docker.compose.project=$PROJECT_NAME")
# IDs/names are Docker-generated tokens; an empty list needs no inspection.
# shellcheck disable=SC2086
verify_existing_ownership container '{{index .Config.Labels "io.pandbox.install.managed"}} {{index .Config.Labels "io.pandbox.install.project"}} {{index .Config.Labels "io.pandbox.install.state"}} {{index .Config.Labels "io.pandbox.install.attempt"}}' $existing_containers
if [ "$PRIVATE_GATEWAY" -eq 0 ] && [ -n "$existing_containers" ]; then
 gateway=$(docker ps -aq --filter "label=com.docker.compose.project=$PROJECT_NAME" \
  --filter 'label=com.docker.compose.service=public-gateway') || fail "cannot verify existing ingress ownership"
 if [ -n "$gateway" ]; then
  INSTALL_REASON_CODE=managed_tls_unsupported
  fail "this installation still has a managed gateway; configure operator-managed ingress and remove the verified gateway container as described in the installation guide"
 fi
fi
# shellcheck disable=SC2086
verify_existing_ownership network '{{index .Labels "io.pandbox.install.managed"}} {{index .Labels "io.pandbox.install.project"}} {{index .Labels "io.pandbox.install.state"}} {{index .Labels "io.pandbox.install.attempt"}}' $existing_networks
# shellcheck disable=SC2086
verify_existing_ownership volume '{{index .Labels "io.pandbox.install.managed"}} {{index .Labels "io.pandbox.install.project"}} {{index .Labels "io.pandbox.install.state"}} {{index .Labels "io.pandbox.install.attempt"}}' $existing_volumes
# Validate bundle identity before allocating state or changing running services.
. "$ROOT_DIR/deploy/release-assets.sh"
ASSETS_DIGEST=$(pandbox_release_assets_digest "$ROOT_DIR")
if [ -n "$COMPONENT_MANIFEST" ]; then
 if [ -z "$PUBLIC_RELEASE_DIR" ]; then
  python3 -B "$ROOT_DIR/deploy/release.py" component "$COMPONENT_MANIFEST" --root "$ROOT_DIR" --platform "$TOOL_PLATFORM" || fail "component manifest platform/assets do not match this release bundle"
 fi
 manifest_value() { sed -n "s/^$1=//p" "$COMPONENT_MANIFEST"; }
 SOURCE_SHA=$(manifest_value source_sha)
fi
LOGGING_MODE=stdout_only; LOGGING_DELIVERY=not_configured
if [ -n "$GRAYLOG_ADDR" ]; then LOGGING_MODE=gelf_udp; LOGGING_DELIVERY=unverified; fi
if [ "$GRAYLOG_TRANSPORT" = http ]; then LOGGING_MODE=gelf_http; LOGGING_DELIVERY=receiver_acceptance_pending; fi
set_stage preflight
if [ "$PRIVATE_GATEWAY" -eq 1 ] && [ "$HTTPS_MODE" = managed ]; then
	host_resolves_ipv4 "$DOMAIN" >/dev/null 2>&1 || fail "public domain does not resolve to an IPv4 address: $DOMAIN"
	owned_gateway=$(docker ps -q --filter "label=com.docker.compose.project=$PROJECT_NAME" --filter label=com.docker.compose.service=public-gateway)
	if [ -z "$owned_gateway" ]; then
		for required_port in 80 443; do
			if host_port_in_use "$required_port"; then fail "public TCP port $required_port is already in use; use tls_mode edge with the existing ingress"; fi
		done
	fi
fi
if [ ! -f "$STATE_DIR/installation.json" ] && host_port_in_use "$PORT"; then fail "application TCP port $PORT is already in use"; fi

# A completed installation can be inspected and repaired without allocating
# another build graph. Fresh and interrupted installations still require the
# safety margin before they create images, containers, or durable data.
if [ ! -f "$STATE_DIR/installation.json" ] || [ "$(jq -r .install_stage "$STATE_DIR/installation.json")" != complete ]; then
	state_parent=$(dirname "$STATE_DIR")
	while [ ! -d "$state_parent" ]; do state_parent=$(dirname "$state_parent"); done
	available_kb=$(df -Pk "$state_parent" 2>/dev/null | awk 'NR==2 {print $4}' || true)
	if [ -n "$available_kb" ] && [ "$available_kb" -lt 5242880 ]; then fail "at least 5 GiB free disk space is required"; fi
fi


progress "logging: mode=$LOGGING_MODE environment=${GRAYLOG_ENV:-} producer_identity=source_sha delivery=$LOGGING_DELIVERY"
case "$LOGGING_MODE" in
 stdout_only) progress "Remote logging is disabled; no remote logs will be sent.";;
 gelf_http) progress "Acknowledged GELF HTTP is configured for manager and worker; production receiver acceptance remains pending.";;
 *) progress "GELF UDP is configured for manager and worker; delivery requires a receiver receipt.";;
esac
progress "preflight: Engine=$SELECTED_ENGINE_ID server=$SELECTED_SERVER_VERSION context=$PINNED_DOCKER_CONTEXT platform=$TOOL_PLATFORM source=$SOURCE_SHA project=$PROJECT_NAME public_url=$URL binding=$PANDBOX_CONFIG_BIND:$PORT"
umask 077
CURRENT_STAGE=state
[ ! -L "$STATE_DIR" ] || fail "state directory must not be a symbolic link"
if [ -d "$STATE_DIR" ]; then [ "$(host_stat %u "$STATE_DIR")" = "$(id -u)" ] || fail "state directory belongs to another owner"; fi
mkdir -p "$STATE_DIR"
if [ -n "$PUBLIC_RELEASE_DIR" ]; then [ ! -L "$STATE_DIR/install.lock" ] || fail "installation lock must not be a symbolic link"; fi
exec 9>"$STATE_DIR/install.lock"
host_lock "$LOCK_FD" || fail "another installer is already using $STATE_DIR"
# Keep the new public state fresh until the exact authenticated inputs commit.
if [ -z "$PUBLIC_RELEASE_DIR" ]; then INSTALL_STATE_OWNED=1; fi
pool_file=
# Between the stop for a slice change and its preparation, any refusal or
# interruption starts again exactly the services that ran before the stop,
# as the same containers. A slice unit already changed keeps its new limits.
slice_owners=
slice_window=0
restore_slice_owners() {
 local owner service
 [ "$slice_window" = 1 ] || return 0
 slice_window=0
 for owner in $slice_owners; do
  service=${owner%%:*}
  if cleanup_docker start "${owner#*:}" >/dev/null 2>&1; then
   printf '%s: started %s again as it ran before; the sandbox slice may already have its new limits\n' "$PROGRAM" "$service" >&2
  else
   printf '%s: %s did not start again; repeat this same apply command after Docker recovers\n' "$PROGRAM" "$service" >&2
  fi
 done
}
finish_install() {
 result=$?
 trap - EXIT
 restore_slice_owners
 if [ -n "${pool_file:-}" ]; then rm -f -- "$pool_file"; fi
 if [ "$result" -ne 0 ] && [ "$INSTALL_FAILURE_RECORDED" = 0 ]; then INSTALL_REASON_CODE=${INSTALL_REASON_CODE:-${CURRENT_STAGE}_operation_failed}; record_install_status failed "command failed during $CURRENT_STAGE (exit $result)" || true; fi
 if command -v cleanup_source >/dev/null 2>&1; then cleanup_source; fi
 exit "$result"
}
trap finish_install EXIT
interrupt_install() {
 # A forwarded second signal must not interrupt the status write or cleanup.
 trap '' HUP INT TERM
 INSTALL_FAILURE_RECORDED=1
 INSTALL_REASON_CODE=installation_interrupted
 record_install_status interrupted "installation interrupted"
 restore_slice_owners
 if command -v stop_source_build >/dev/null 2>&1; then stop_source_build; fi
 exit 130
}
trap interrupt_install HUP INT TERM

MANIFEST_ENV="$STATE_DIR/installation.env"
MANIFEST_JSON="$STATE_DIR/installation.json"
BOOTSTRAP_ISSUED=0
BOOTSTRAP_GENERATION=0
HANDOFF_STATE=unissued
INSTALL_ATTEMPT_ID=
INSTALL_STAGE=intent
INSTALLATION_ID=
EXISTING_MANIFEST=0
MODE=$REQUESTED_MODE; URL=$REQUESTED_URL
if [ -n "$PUBLIC_RELEASE_DIR" ]; then
 public_state prepare --lock-fd "$LOCK_FD" || fail "could not preserve the verified public release"
 INSTALL_STATE_OWNED=1
elif [ -f "$STATE_DIR/public/config.json" ]; then
 fail "use the public bootstrap for this installation"
fi
mkdir -p "$STATE_DIR/worker" "$STATE_DIR/worker/buildx" "$STATE_DIR/worker/cache" "$STATE_DIR/worker/tmp" "$STATE_DIR/worker/docker-config" "$STATE_DIR/secrets" "$STATE_DIR/diagnostics"
if [ "$PRIVATE_GATEWAY" -eq 1 ]; then mkdir -p "$STATE_DIR/caddy"; chmod 0750 "$STATE_DIR/caddy"; fi
host_prepare_diagnostics "$STATE_DIR/diagnostics"
chmod 0750 "$STATE_DIR" "$STATE_DIR/worker" "$STATE_DIR/secrets"
chmod 0700 "$STATE_DIR/worker/buildx" "$STATE_DIR/worker/cache" "$STATE_DIR/worker/tmp"
if [ -f "$MANIFEST_JSON" ]; then
 EXISTING_MANIFEST=1
 read_manifest
else
 INSTALL_ATTEMPT_ID=$(openssl rand -hex 16)
 write_manifest_json
fi
# Identity is checked under the state lock before the first Docker mutation,
# including pulls of prepared release components.
if [ -n "$COMPONENT_MANIFEST" ]; then
 for component in manager tool_worker sandbox_base; do
  prepared=$(manifest_value "$component")
  docker image inspect "$prepared" >/dev/null 2>&1 || docker pull --platform "$TOOL_PLATFORM" "$prepared" >/dev/null || fail "prepared image unavailable"
  [ "$(docker image inspect "$prepared" --format '{{.Os}}/{{.Architecture}}')" = "$TOOL_PLATFORM" ] || fail "prepared component platform mismatch"
  revision=$(docker image inspect "$prepared" --format '{{index .Config.Labels "org.opencontainers.image.revision"}}')
  if [ "$component" != sandbox_base ] || [ -n "$revision" ]; then
   [ "$revision" = "$SOURCE_SHA" ] || fail "mixed component release"
  fi
 done
 prepared_prerequisites=$(manifest_value sandbox_prerequisites)
 docker image inspect "$prepared_prerequisites" >/dev/null 2>&1 || docker pull --platform "$TOOL_PLATFORM" "$prepared_prerequisites" >/dev/null || fail "prepared prerequisites unavailable"
 [ "$(docker image inspect "$prepared_prerequisites" --format '{{.Os}}/{{.Architecture}}')" = "$TOOL_PLATFORM" ] || fail "prepared prerequisite platform mismatch"
 [ "$(docker image inspect "$(manifest_value sandbox_base)" --format '{{index .Config.Labels "io.pandbox.dependencies.base"}}')" = "$prepared_prerequisites" ] || fail "runtime prerequisite identity does not match release manifest"
fi


KEY_FILE="$STATE_DIR/secrets/pandbox_encryption_key"
case $INSTALL_STAGE in secrets_ready|owner_created|complete)
	[ -f "$KEY_FILE" ] || fail "durable encryption key is missing; refusing to replace it";;
esac
if [ -L "$KEY_FILE" ]; then fail "encryption key must not be a symbolic link"; fi
if [ ! -f "$KEY_FILE" ]; then openssl rand -base64 32 | atomic_write_owned "$KEY_FILE" 0440 65532:65532; fi
decoded_key=$(mktemp "$STATE_DIR/secrets/key-check.tmp.XXXXXX")
if ! (set -o pipefail; host_read_owned "$KEY_FILE" | base64 -d >"$decoded_key") 2>/dev/null; then rm -f "$decoded_key"; fail "durable encryption key is invalid; refusing to replace it"; fi
decoded_key_size=$(wc -c <"$decoded_key" | tr -d ' ')
rm -f "$decoded_key"
[ "$decoded_key_size" = 32 ] || fail "durable encryption key is invalid; refusing to replace it"
# Grant metadata access before the unprivileged stat on repeat apply. A key
# created by a previous interrupted apply can be unreadable to Desktop's user.
host_allow_user_read "$KEY_FILE" || { INSTALL_REASON_CODE=encryption_key_access_denied; fail "cannot grant Docker Desktop read/metadata access to $KEY_FILE; run sudo -v and repeat apply"; }
if [ "$(host_stat %u:%g "$KEY_FILE")" != 65532:65532 ] || [ "$(host_stat %a "$KEY_FILE")" != 440 ]; then
	# Repair metadata left by an interrupted older installer without changing
	# the durable key bytes. chown may clear mode bits, so chmod is last.
	host_chown 65532:65532 "$KEY_FILE"
	host_chmod_owned 0440 "$KEY_FILE"
fi
[ "$(host_stat %u:%g "$KEY_FILE")" = 65532:65532 ] && [ "$(host_stat %a "$KEY_FILE")" = 440 ] || fail "encryption key ownership and permissions could not be repaired"
host_allow_user_read "$KEY_FILE" || { INSTALL_REASON_CODE=encryption_key_access_denied; fail "cannot retain Docker Desktop read/metadata access to $KEY_FILE; run sudo -v and repeat apply"; }
record_secrets_ready
if [ "$PRIVATE_GATEWAY" -eq 1 ]; then
	if [ "$MODE" = public ]; then printf '%s {\n  reverse_proxy pandbox:8080 {\n    stream_timeout 24h\n    stream_close_delay 5m\n  }\n}\n' "$DOMAIN" | atomic_write "$STATE_DIR/caddy/public.Caddyfile" 0644; else printf ':8443 {\n  tls internal\n  reverse_proxy pandbox:8080 {\n    stream_timeout 24h\n    stream_close_delay 5m\n  }\n}\n' | atomic_write "$STATE_DIR/caddy/public.Caddyfile" 0644; fi
fi

APP_IMAGE="${PROJECT_NAME}-pandbox:${SOURCE_SHA}"
WORKER_IMAGE="${PROJECT_NAME}-tool-worker:${SOURCE_SHA}"
BASE_IMAGE="${PROJECT_NAME}-sandbox-base:${SOURCE_SHA}-${IMAGE_ARCH}"
PREREQUISITE_IMAGE="${PROJECT_NAME}-sandbox-prerequisites:${IMAGE_ARCH}"
XTERM_ARTIFACT_IMAGE="${PROJECT_NAME}-xterm-artifacts:${SOURCE_SHA}-${IMAGE_ARCH}"
GO_ARTIFACT_IMAGE="${PROJECT_NAME}-go-artifacts:${SOURCE_SHA}-${IMAGE_ARCH}"
WEB_ARTIFACT_IMAGE="${PROJECT_NAME}-web-artifacts:${SOURCE_SHA}-${IMAGE_ARCH}"
cleanup_source_artifacts() {
	cleanup_docker image rm "$XTERM_ARTIFACT_IMAGE" "$GO_ARTIFACT_IMAGE" "$WEB_ARTIFACT_IMAGE" >/dev/null 2>&1 || true
}
set_stage component_build
IMAGE_MANIFEST="$STATE_DIR/image-manifest.json"
REUSE_LOCAL_COMPONENTS=0
if [ -z "$COMPONENT_MANIFEST" ] && [ -f "$IMAGE_MANIFEST" ] && grep -Fq "\"source_sha\":\"$SOURCE_SHA\"" "$IMAGE_MANIFEST"; then
	if docker image inspect "$APP_IMAGE" "$WORKER_IMAGE" "$BASE_IMAGE" >/dev/null 2>&1; then
		stored_app_id=$(docker image inspect "$APP_IMAGE" --format '{{.Id}}')
		stored_worker_id=$(docker image inspect "$WORKER_IMAGE" --format '{{.Id}}')
		stored_base_id=$(docker image inspect "$BASE_IMAGE" --format '{{.Id}}')
		if grep -Fq "\"manager\":\"$stored_app_id\"" "$IMAGE_MANIFEST" && \
			grep -Fq "\"worker\":\"$stored_worker_id\"" "$IMAGE_MANIFEST" && \
			grep -Fq "\"sandbox_base\":\"$stored_base_id\"" "$IMAGE_MANIFEST"; then
			REUSE_LOCAL_COMPONENTS=1
		fi
	fi
fi
if [ -n "$COMPONENT_MANIFEST" ]; then
	progress "pulling verified prepared Pandbox components"
	prepared_app=$(manifest_value manager)
 prepared_worker=$(manifest_value tool_worker)
 prepared_base=$(manifest_value sandbox_base)
	docker tag "$prepared_app" "$APP_IMAGE"
	docker tag "$prepared_worker" "$WORKER_IMAGE"
	docker tag "$prepared_base" "$BASE_IMAGE"
elif [ "$REUSE_LOCAL_COMPONENTS" -eq 1 ]; then
	progress "reusing verified local Pandbox components for $SOURCE_SHA"
else
	progress "building Pandbox, runtime base, and tool worker sequentially"
	SOURCE_TEMP=$(mktemp -d)
	source "$ROOT_DIR/deploy/source-build.sh"
	cleanup_source() { rm -rf -- "$SOURCE_TEMP"; cleanup_source_artifacts; }
	# The common EXIT handler also cleans temporary source artifacts.
	BUILD_PID=
	stop_source_build() {
		if [ -n "$BUILD_PID" ]; then
			kill -TERM "-$BUILD_PID" >/dev/null 2>&1 || true
			stop_deadline=$(( $(date +%s) + 10 ))
			[ "$stop_deadline" -le "$INSTALL_DEADLINE" ] || stop_deadline=$INSTALL_DEADLINE
			while kill -0 "$BUILD_PID" >/dev/null 2>&1 && [ "$(date +%s)" -lt "$stop_deadline" ]; do sleep 1; done
			kill -KILL "-$BUILD_PID" >/dev/null 2>&1 || true
			wait "$BUILD_PID" >/dev/null 2>&1 || true
			BUILD_PID=
		fi
	}
	run_source_build() {
		remaining=$((INSTALL_WORK_DEADLINE - $(date +%s))); [ "$remaining" -gt 0 ] || fail "installation work deadline expired before source build"
		pandbox_source_build_command "$@" || return
		"${SESSION_RUNNER[@]}" "$TIMEOUT_BIN" --signal=TERM --kill-after=15s "$((remaining < 600 ? remaining : 600))s" "${PANDBOX_SOURCE_COMMAND[@]}" &
		BUILD_PID=$!
		if wait "$BUILD_PID"; then build_status=0; else build_status=$?; fi
		BUILD_PID=
		[ "$build_status" -eq 0 ] || return "$build_status"
		pandbox_source_build_record
	}
	git -c "safe.directory=$GIT_ROOT" -C "$ROOT_DIR" archive --format=tar --prefix=pandbox/ "$SOURCE_SHA" -- . | tar -xf - -C "$SOURCE_TEMP"
	BUILD_ROOT="$SOURCE_TEMP/pandbox"
	# The source installer and local development use one dependency graph and
	# the same Dockerfiles. The runner function keeps installer cancellation in
	# control of the complete build process group.
	PANDBOX_BUILD_RUNNER=run_source_build
	PANDBOX_BUILD_PLATFORM="$TOOL_PLATFORM"
	PANDBOX_BUILD_REVISION="$SOURCE_SHA"
	PANDBOX_BUILD_SOURCE="$SOURCE_URL"
	PANDBOX_BUILD_VERSION="$SOURCE_VERSION"
	PANDBOX_XTERM_ARTIFACT_IMAGE="$XTERM_ARTIFACT_IMAGE"
	PANDBOX_GO_ARTIFACT_IMAGE="$GO_ARTIFACT_IMAGE"
	PANDBOX_WEB_ARTIFACT_IMAGE="$WEB_ARTIFACT_IMAGE"
	PANDBOX_APP_IMAGE="$APP_IMAGE"
	PANDBOX_WORKER_IMAGE="$WORKER_IMAGE"
	PANDBOX_BASE_IMAGE="$BASE_IMAGE"
	PANDBOX_PREREQUISITE_IMAGE="$PREREQUISITE_IMAGE"
	. "$BUILD_ROOT/deploy/build-local-images-lib.sh"
	pandbox_build_local_images "$BUILD_ROOT"
	cleanup_source_artifacts
fi
APP_IMAGE_ID=$(docker image inspect "$APP_IMAGE" --format '{{.Id}}')
WORKER_IMAGE_ID=$(docker image inspect "$WORKER_IMAGE" --format '{{.Id}}')
BASE_IMAGE_ID=$(docker image inspect "$BASE_IMAGE" --format '{{.Id}}')
for image in "$APP_IMAGE" "$WORKER_IMAGE" "$BASE_IMAGE"; do
	[ "$(docker image inspect "$image" --format '{{.Os}}/{{.Architecture}}')" = "$TOOL_PLATFORM" ] || fail "built image platform does not match Docker Server: $image"
done
for image in "$APP_IMAGE" "$WORKER_IMAGE" "$BASE_IMAGE"; do
	revision=$(docker image inspect "$image" --format '{{index .Config.Labels "org.opencontainers.image.revision"}}')
	if [ "$image" != "$BASE_IMAGE" ] || [ -n "$revision" ]; then
		[ "$revision" = "$SOURCE_SHA" ] || fail "built image revision label does not match source: $image"
	fi
done
PREREQUISITE_IDENTITY=$(docker image inspect "$BASE_IMAGE_ID" --format '{{index .Config.Labels "io.pandbox.dependencies.base"}}')
printf '%s' "$PREREQUISITE_IDENTITY" | grep -Eq '^(sha256:[0-9a-f]{64}|.+@sha256:[0-9a-f]{64})$' || fail "runtime prerequisite identity is missing or mutable"
[ "$(docker image inspect "$PREREQUISITE_IDENTITY" --format '{{.Os}}/{{.Architecture}}')" = "$TOOL_PLATFORM" ] || fail "runtime prerequisites unavailable on the selected Engine/platform"
if [ -f "$IMAGE_MANIFEST" ] && grep -Fq "\"source_sha\":\"$SOURCE_SHA\"" "$IMAGE_MANIFEST"; then
	grep -Fq "\"manager\":\"$APP_IMAGE_ID\"" "$IMAGE_MANIFEST" && grep -Fq "\"worker\":\"$WORKER_IMAGE_ID\"" "$IMAGE_MANIFEST" && grep -Fq "\"sandbox_base\":\"$BASE_IMAGE_ID\"" "$IMAGE_MANIFEST" || fail "rebuilding the same source SHA produced different component image identities"
fi
printf '{"source_sha":"%s","platform":"%s","images":{"manager":"%s","worker":"%s","sandbox_base":"%s"}}\n' "$SOURCE_SHA" "$TOOL_PLATFORM" "$APP_IMAGE_ID" "$WORKER_IMAGE_ID" "$BASE_IMAGE_ID" | atomic_write "$IMAGE_MANIFEST" 0600


export PANDBOX_STATE_DIR="$STATE_DIR" PANDBOX_BUILDX_STATE_DIR="$STATE_DIR/worker/buildx"
export PANDBOX_ENGINE_ID="$SELECTED_ENGINE_ID"
export PANDBOX_WORKER_DOCKER_CONFIG_DIR="${PANDBOX_WORKER_DOCKER_CONFIG_DIR:-$STATE_DIR/worker/docker-config}"
export PANDBOX_TOOL_CACHE_DIR="$STATE_DIR/worker/cache" PANDBOX_TOOL_TMP_DIR="$STATE_DIR/worker/tmp" PANDBOX_ENCRYPTION_KEY_FILE="$KEY_FILE"
export PANDBOX_APP_IMAGE="$APP_IMAGE_ID" PANDBOX_WORKER_IMAGE="$WORKER_IMAGE_ID" PANDBOX_SANDBOX_BASE_IMAGE="$BASE_IMAGE_ID"
export PANDBOX_PORT="$PORT" PANDBOX_BIND_ADDRESS=127.0.0.1
[ -z "$PANDBOX_CONFIG_BIND" ] || PANDBOX_BIND_ADDRESS=$PANDBOX_CONFIG_BIND
export PANDBOX_TOOL_PLATFORM="$TOOL_PLATFORM" PANDBOX_PUBLIC_ORIGIN="$URL"
compose() { docker compose --env-file /dev/null --project-name "$PROJECT_NAME" --file "$COMPOSE_FILE" --profile managed-mongo --profile managed-proxy "$@" </dev/null; }
# A diagnostic is optional: it never calls fail, so it cannot replace the
# failure being reported, and it is skipped near the work deadline.
optional_compose() {
 local remaining=$((INSTALL_WORK_DEADLINE - $(date +%s) - 5))
 [ "$remaining" -ge 5 ] || return 0
 command "$TIMEOUT_BIN" --signal=TERM --kill-after=2s "$((remaining < 30 ? remaining : 30))s" docker --context "$PINNED_DOCKER_CONTEXT" compose --env-file /dev/null --project-name "$PROJECT_NAME" --file "$COMPOSE_FILE" --profile managed-mongo --profile managed-proxy "$@" </dev/null || true
}
bounded_compose_exec() { remaining=$((INSTALL_WORK_DEADLINE - $(date +%s))); [ "$remaining" -gt 0 ] || fail "installation work deadline expired"; command "$TIMEOUT_BIN" --signal=TERM --kill-after=15s "$((remaining < 660 ? remaining : 660))s" docker --context "$PINNED_DOCKER_CONTEXT" compose --env-file /dev/null --project-name "$PROJECT_NAME" --file "$COMPOSE_FILE" exec -T --interactive=false "$@" </dev/null; }
PANDBOX_DEPLOYMENT_OWNER="$PROJECT_NAME"
PANDBOX_INSTALL_ATTEMPT="$INSTALL_ATTEMPT_ID"
export PANDBOX_INSTALL_ATTEMPT
export PANDBOX_DEPLOYMENT_OWNER
compose config >/dev/null

# Quiesce both durable mutation owners before dependency replacement.
set_stage quiesce
if [ -f "$STATE_DIR/applied-release.json" ]; then
 [ "$(jq -r '.docker_context' "$STATE_DIR/applied-release.json")" = "$PINNED_DOCKER_CONTEXT" ] && [ "$(jq -r '.engine_id' "$STATE_DIR/applied-release.json")" = "$(docker info --format '{{.ID}}')" ] || fail "state belongs to another Docker context/Engine"
fi
# A local systemd Engine runs sandboxes in this installation's slice. Only
# that case depends on the running Manager below; cgroupfs, an Engine without
# systemd and Docker Desktop keep the ordinary repair path.
engine_info=
slice_used=false
# Every slice step shares the remaining work budget. systemd_pool.py bounds
# its own systemctl calls by --seconds on its monotonic clock; the outer
# timeout, with room for its kill, ends before the work deadline, so the
# cleanup reserve stays for restoring the previous services. A spent budget
# returns 124, as timeout(1) does, and only the caller records the reason:
# fail inside a command substitution would not reach the parent shell.
SLICE_KILL_SECONDS=3
# A slice change on a repeated install needs the stop of both services (20 s
# and its check) and then the preparation with its activation reserve.
SLICE_STOP_SECONDS=25
SLICE_PREPARE_SECONDS=20
slice_cli() {
 local seconds=$((INSTALL_WORK_DEADLINE - $(date +%s) - SLICE_KILL_SECONDS))
 [ "$seconds" -gt 0 ] || { printf '%s: installation work deadline reached before the sandbox slice step\n' "$PROGRAM" >&2; return 124; }
 printf '%s' "$engine_info" | command "$TIMEOUT_BIN" --signal=TERM --kill-after=2s "${seconds}s" python3 -I "$ROOT_DIR/deploy/systemd_pool.py" --seconds "$seconds" "$@"
}
slice_failed() {
 [ "$1" -ne 124 ] || INSTALL_REASON_CODE=installation_deadline_exceeded
 shift
 fail "$*"
}
if [ "$INSTALL_HOST" = Linux ]; then
 engine_info=$(docker info --format '{{json .}}') || fail "the local Docker Engine is unavailable"
 printf '%s' "$engine_info" | jq -e --arg engine "$SELECTED_ENGINE_ID" '.ID == $engine' >/dev/null || { INSTALL_REASON_CODE=local_engine_mismatch; fail "the selected Docker Engine changed"; }
 slice_used=$(printf '%s' "$engine_info" | python3 -I "$ROOT_DIR/deploy/systemd_pool.py" --applies) || fail "cannot confirm the systemd sandbox slice"
fi
# On a repeated install the running Manager confirms its installation ID and
# the slice is checked, without changes, before anything stops. The services
# that run are remembered by container ID, so a refusal after the stop starts
# exactly them again. Owners that run, restart or pause without a confirmed
# ID are not stopped. A fresh installation prepares the slice once it has ID.
slice_id=
if [ "$slice_used" = true ] && [ "$EXISTING_MANIFEST" -eq 1 ]; then
 manager_running=0
 for service in pandbox tool-worker; do
  owner_id=$(compose ps -a -q "$service") || fail "cannot observe $service before the stop; nothing was stopped"
  [ -n "$owner_id" ] || continue
  case $owner_id in *[!A-Za-z0-9]*) fail "cannot observe one $service container before the stop; nothing was stopped";; esac
  owner_state=$(docker inspect --format '{{.State.Running}} {{.State.Restarting}} {{.State.Paused}}' "$owner_id") || fail "cannot observe $service before the stop; nothing was stopped"
  case $owner_state in
   'true false false') slice_owners="$slice_owners $service:$owner_id"; [ "$service" = tool-worker ] || manager_running=1;;
   'false false false') ;;
   *) fail "$service is restarting or paused, so the installation ID cannot be confirmed; nothing was stopped";;
  esac
 done
 if [ "$manager_running" -eq 1 ]; then
  running_status=$(compose exec -T --interactive=false pandbox /app/pandbox auth bootstrap-status --output json) || fail "the running Manager did not confirm the installation ID; nothing was stopped"
  slice_id=$(printf '%s' "$running_status" | jq -er '.installation_id | select(type == "string" and test("^[a-f0-9]{32}$"))') || fail "the running Manager did not confirm the installation ID; nothing was stopped"
  [ -z "$INSTALLATION_ID" ] || [ "$INSTALLATION_ID" = "$slice_id" ] || fail "the running Manager belongs to another installation; nothing was stopped"
 elif [ -n "$slice_owners" ]; then
  fail "the tool worker runs without a Manager that confirms the installation ID; nothing was stopped"
 fi
 if [ -n "$slice_id" ]; then
  slice_cli --check "$slice_id" >/dev/null || slice_failed $? "cannot confirm the systemd sandbox slice; nothing was stopped"
  [ $((INSTALL_WORK_DEADLINE - $(date +%s))) -ge $((SLICE_STOP_SECONDS + SLICE_PREPARE_SECONDS + SLICE_KILL_SECONDS)) ] || { INSTALL_REASON_CODE=installation_deadline_exceeded; fail "too little installation time remains to stop the services and prepare the sandbox slice; nothing was stopped"; }
 fi
fi
[ -z "$slice_id" ] || slice_window=1
compose --profile tools stop --timeout 20 pandbox tool-worker || fail "could not stop installation mutation owners"
for service in pandbox tool-worker; do
 old_id=$(compose ps -a -q "$service")
 [ -z "$old_id" ] || [ "$(docker inspect --format '{{.State.Running}}' "$old_id")" = false ] || fail "mutation owner remains running"
done
# A room can start between the check and the stop, so the decision is taken
# again now, with the write and activation, before any dependency changes.
if [ -n "$slice_id" ]; then
 pool_overlay=$(slice_cli "$slice_id") || slice_failed $? "cannot prepare the systemd sandbox slice after the stop"
 slice_window=0
fi
if [ "$PRIVATE_GATEWAY" -eq 1 ] && [ "$HTTPS_MODE" = edge ]; then
 # Stop only this installation's previously managed ingress, when switching
 # to an existing edge. Never touch the legacy project's ingress or ports.
 compose --profile managed-public stop --timeout 20 public-gateway || fail "could not stop owned public gateway"
fi
progress "starting installation-owned infrastructure"
set_stage dependencies
compose up -d --no-build --wait --wait-timeout 60 mongo docker-proxy || { INSTALL_REASON_CODE=dependency_unavailable; fail "managed dependencies did not become healthy"; }

# A machine helper never consumes SSH PTY stdin. On failure stop its exact
# owned container; a shell timeout alone does not stop the Docker workload.
helper_sequence=0
machine_run() {
 local helper_name result=0 observed
 helper_sequence=$((helper_sequence + 1))
 helper_name="$PROJECT_NAME-helper-$INSTALL_ATTEMPT_ID-$helper_sequence"
 compose --profile tools run --rm -T --interactive=false --name "$helper_name" --no-deps "$@" </dev/null || result=$?
 if [ "$result" -ne 0 ]; then
  if observed=$(cleanup_docker container inspect "$helper_name" --format '{{index .Config.Labels "io.pandbox.install.managed"}} {{index .Config.Labels "io.pandbox.install.project"}} {{index .Config.Labels "io.pandbox.install.state"}} {{index .Config.Labels "io.pandbox.install.attempt"}}' 2>/dev/null); then
   [ "$observed" = "true $PROJECT_NAME $STATE_DIR $INSTALL_ATTEMPT_ID" ] || { INSTALL_REASON_CODE=helper_ownership_mismatch; fail "helper ownership mismatch; refusing cleanup"; }
   cleanup_docker container rm -f -v "$helper_name" >/dev/null || { INSTALL_REASON_CODE=helper_cleanup_failed; fail "failed helper workload cleanup is unconfirmed"; }
  else
   printf '%s: failed helper %s could not be observed; cleanup is unconfirmed, repeat this same apply command after Docker recovery\n' "$PROGRAM" "$helper_name" >&2
  fi
 fi
 return "$result"
}
progress "checking the worker's Docker Engine and sandbox base"
set_stage worker_runtime_identity
worker_engine=$(machine_run --entrypoint docker tool-worker info --format '{{.ID}}') || fail "worker Docker Engine unavailable"
worker_base=$(machine_run --entrypoint docker tool-worker image inspect --format '{{.Id}} {{.Os}}/{{.Architecture}}' "$BASE_IMAGE_ID") || fail "worker sandbox base unavailable"
[ "$worker_engine" = "$SELECTED_ENGINE_ID" ] && [ "$worker_base" = "$BASE_IMAGE_ID $TOOL_PLATFORM" ] || { INSTALL_REASON_CODE=local_engine_mismatch; fail "worker reports another Engine or sandbox base"; }
set_stage owner_bootstrap
status=$(machine_run pandbox auth bootstrap-status --output json) || fail "owner bootstrap status unavailable"
owner_setup=$(printf '%s' "$status" | jq -er 'if (.setup_state|type)=="string" then .setup_state else error("invalid owner setup state") end') || fail "invalid owner bootstrap status"
current_bootstrap_generation=$(printf '%s' "$status" | sed -n 's/.*"bootstrap_generation":\([0-9][0-9]*\).*/\1/p')
case $owner_setup in
 active) ALREADY_CONFIGURED=1;;
 password_setup_required) ALREADY_CONFIGURED=0; BOOTSTRAP_ISSUED=1;;
 '') [ "$BOOTSTRAP_ISSUED" -eq 0 ] || fail "durable owner is missing; refusing to replace it"; ALREADY_CONFIGURED=0;;
 *) fail "unsupported owner bootstrap state";;
esac
bootstrap_json=
HANDOFF_CREATED=0
if [ "$ALREADY_CONFIGURED" -eq 0 ] && [ "$BOOTSTRAP_ISSUED" -eq 0 ]; then
	progress "creating the installation owner"
	bootstrap_json=$(machine_run pandbox auth bootstrap --username "$USERNAME" --output json)
	BOOTSTRAP_ISSUED=1
	BOOTSTRAP_GENERATION=$(printf '%s' "$bootstrap_json" | sed -n 's/.*"bootstrap_generation":\([0-9][0-9]*\).*/\1/p')
	[ -n "$BOOTSTRAP_GENERATION" ] || fail "bootstrap generation could not be recorded"
	HANDOFF_STATE=prepared
	INSTALL_STAGE=owner_created; write_manifest_json
elif [ "$ALREADY_CONFIGURED" -eq 0 ]; then
	case $HANDOFF_STATE in
		prepared)
			if [ "$BOOTSTRAP_GENERATION" -eq 0 ] || [ -z "$current_bootstrap_generation" ] || [ "$current_bootstrap_generation" != "$BOOTSTRAP_GENERATION" ]; then
				# The credential generation is not owned by this installer attempt.
				# Preserve it and require an explicit operator action.
				HANDOFF_STATE=external
				write_manifest_json
			fi;;
		handed_off|external) ;;
		unissued)
			HANDOFF_STATE=external
			write_manifest_json;;
	esac
fi
status=$(machine_run pandbox auth bootstrap-status --output json)
INSTALLATION_ID=$(printf '%s' "$status" | jq -er .installation_id)
case $INSTALLATION_ID in ''|*[!a-f0-9]*) fail "installation ID could not be verified";; esac
[ -z "$slice_id" ] || [ "$INSTALLATION_ID" = "$slice_id" ] || fail "installation ID changed after the sandbox slice was prepared"
write_manifest_json

progress "verifying real manager Docker capabilities"
set_stage runtime_capabilities
manager_probe=$(machine_run pandbox runtime verify --installation-id "$INSTALLATION_ID") || fail "manager Docker capabilities unavailable"
printf '%s' "$manager_probe" | jq -e --arg engine "$SELECTED_ENGINE_ID" --arg base "$BASE_IMAGE_ID" --arg platform "$TOOL_PLATFORM" '.status=="ready" and .local_image=={engine_id:$engine,image_id:$base,platform:$platform}' >/dev/null || { INSTALL_REASON_CODE=local_engine_mismatch; fail "manager reports another Engine or sandbox base"; }
printf '%s\n' "$manager_probe" | atomic_write "$STATE_DIR/runtime-verification.json" 0600

progress "starting backend and tool worker"
set_stage application_readiness
if [ "$slice_used" = true ] && [ -z "$slice_id" ]; then
 pool_overlay=$(slice_cli "$INSTALLATION_ID") || slice_failed $? "cannot confirm the systemd sandbox slice"
fi
if [ -n "$pool_overlay" ]; then
 pool_file=$(mktemp "$STATE_DIR/pool-override.XXXXXX")
 printf '%s\n' "$pool_overlay" >"$pool_file"
fi
# Every start that can create or recreate the Manager uses the same host
# overlay. The gateway depends on a healthy Manager, so Compose reconciles it.
runtime_compose() { if [ -n "$pool_file" ]; then compose --file "$pool_file" "$@"; else compose "$@"; fi; }
runtime_compose --profile tools up -d --no-build pandbox tool-worker
if [ "$PRIVATE_GATEWAY" -eq 1 ] && [ "$HTTPS_MODE" = managed ]; then runtime_compose up -d --no-build public-gateway; fi
for _ in $(awk 'BEGIN { for (i=1; i<=60; i++) print i }'); do compose exec -T --interactive=false pandbox /app/pandbox healthcheck >/dev/null 2>&1 && break; sleep 1; done
if ! compose exec -T --interactive=false pandbox /app/pandbox healthcheck >/dev/null 2>&1; then
	compose ps --all >&2 || true
	compose logs --no-color --tail 100 pandbox tool-worker docker-proxy mongo >&2 || true
	fail "backend readiness check failed"
fi
for _ in $(awk 'BEGIN { for (i=1; i<=60; i++) print i }'); do [ "$(docker inspect --format '{{.State.Health.Status}}' "$(compose ps -q tool-worker)" 2>/dev/null || true)" = healthy ] && break; sleep 1; done
if [ "$(docker inspect --format '{{.State.Health.Status}}' "$(compose ps -q tool-worker)")" != healthy ]; then
	compose ps --all >&2 || true
	compose logs --no-color --tail 100 tool-worker mongo >&2 || true
	fail "tool worker heartbeat is not ready"
fi
readiness_url=$URL
readiness_options=(-q --connect-timeout 2 --max-time 10 -fsS)
if [ "$PRIVATE_GATEWAY" -eq 0 ]; then
	readiness_host=$PANDBOX_BIND_ADDRESS
	case "$readiness_host" in
	 0.0.0.0) readiness_host=127.0.0.1;;
	 ::) readiness_host='[::1]';;
	 *:*) readiness_host="[$readiness_host]";;
	esac
	readiness_url="http://$readiness_host:$PORT"
	readiness_options+=(--noproxy '*')
fi
curl "${readiness_options[@]}" "$readiness_url/api/v1/auth/status" >/dev/null || fail "application URL is not ready"
manager_container=$(compose ps -q pandbox)
worker_container=$(compose ps -q tool-worker)
[ "$(docker inspect --format '{{.Image}}' "$manager_container")" = "$APP_IMAGE_ID" ] || fail "running manager image does not match the built immutable image"
[ "$(docker inspect --format '{{.Image}}' "$worker_container")" = "$WORKER_IMAGE_ID" ] || fail "running worker image does not match the built immutable image"
compose exec -T --interactive=false pandbox /app/pandbox version --output=json | grep -F "\"revision\":\"$SOURCE_SHA\"" >/dev/null || fail "manager binary revision does not match the source SHA"
compose exec -T --interactive=false tool-worker /usr/local/bin/pandbox-tool-worker version --output=json | grep -F "\"revision\":\"$SOURCE_SHA\"" >/dev/null || fail "worker binary revision does not match the source SHA"
check_worker_confirmation_socket() {
 if ! "$TIMEOUT_BIN" --signal=TERM --kill-after=2s 8s docker --context "$PINNED_DOCKER_CONTEXT" exec \
     --user 65532:65532 "$worker_container" /usr/local/bin/pandbox-tool-worker environment-probe check </dev/null; then
  fail "the tool worker cannot reach the private Manager confirmation socket"
 fi
}
check_worker_confirmation_socket

set_stage default_preparation
# The wait command bounds its whole run by --timeout and, when that ends
# first, prints the last Default observation as one line. The timeout ends
# 20 seconds inside the work window so that line is still read and saved.
reconcile_window=$((INSTALL_WORK_DEADLINE - $(date +%s) - 20))
[ "$reconcile_window" -le 600 ] || reconcile_window=600
[ "$reconcile_window" -ge 10 ] || { INSTALL_REASON_CODE=installation_deadline_exceeded; fail "installation work deadline reached before Default preparation"; }
# The mode follows the state found on entry. A fresh installation requests
# nothing: Default prepares from the pins shipped in this release, and the
# wait ends when Default admits sandboxes on a verified release. Existing
# state, an interrupted first apply included, keeps the strict wait for a
# requested reconcile.
if [ "$EXISTING_MANIFEST" -eq 0 ]; then
	progress "waiting for the Default environment"
	default_confirmation='Default admits sandboxes on release '
	default_unconfirmed='Pandbox did not confirm that Default admits sandboxes'
	default_wait() { bounded_compose_exec pandbox /app/pandbox tools wait --require-admitted default --timeout "${reconcile_window}s"; }
else
	progress "requesting Default environment preparation"
	default_confirmation='Default profile ready at revision '
	default_unconfirmed='Pandbox did not confirm that Default is ready at the requested revision'
	default_wait() { bounded_compose_exec pandbox /app/pandbox tools reconcile --wait --require-ready default --timeout "${reconcile_window}s"; }
fi
if ! reconcile_output=$(default_wait 2>&1); then
	printf 'Default preparation did not finish:\n' >&2
	printf '%s\n' "$reconcile_output" | tail -c 4096 >&2
	# The wait's plain line: what Default waits for at the deadline, or why
	# its preparation failed. A failure line carries its own remedy.
	observation=$(printf '%s\n' "$reconcile_output" | grep -E '^Default (is|could) |^Default preparation failed: ' | tail -n 1 || true)
	# The full Worker state and log stay on this machine, in a private file:
	# stderr may be published, as in hosted CI.
	diagnostics=$({ optional_compose exec -T --interactive=false pandbox /app/pandbox tools status --output json; optional_compose logs --no-color --tail 100 tool-worker; } 2>&1)
	if [ -n "$diagnostics" ] && printf '%s\n' "$diagnostics" | atomic_write "$STATE_DIR/default-preparation-diagnostics.txt" 0600; then
		printf 'Default preparation diagnostics: %s\n' "$STATE_DIR/default-preparation-diagnostics.txt" >&2
	fi
	# A rerun waits for Default again; a retry time says when that can help.
	case $observation in
		'Default preparation failed: '*) instruction=;;
		*' Pandbox will retry at '*) instruction='Run the installer again after that time.';;
		?*) instruction='Run the installer again.';;
		*) instruction=;;
	esac
	fail "${observation:-required tool warmup failed}${instruction:+ $instruction}"
fi
tools_status=$(compose exec -T --interactive=false pandbox /app/pandbox tools status --output json)
# Nested Metadata, Builder and Materializer conditions also carry a status.
printf '%s' "$tools_status" | jq -e '.status == "ready"' >/dev/null || fail "tool builder is not ready"
printf '%s' "$reconcile_output" | grep -F "$default_confirmation" >/dev/null || fail "$default_unconfirmed"
if [ "$PRIVATE_GATEWAY" -eq 0 ]; then check_worker_confirmation_socket; fi

record_completed_installation() {
	printf '{"source_sha":"%s","assets_digest":"%s","config_digest":"%s","docker_context":"%s","engine_id":"%s"}\n' "$SOURCE_SHA" "$ASSETS_DIGEST" "$(pandbox_sha256 "$CONFIG_FILE" | awk '{print $1}')" "$PINNED_DOCKER_CONTEXT" "$(docker info --format '{{.ID}}')" | atomic_write "$STATE_DIR/applied-release.json" 0600
	CURRENT_STAGE=complete
	INSTALL_STAGE=complete; write_manifest_json
	python3 -B "$ROOT_DIR/deploy/prepared-update.py" --record-settings --state-dir "$STATE_DIR" --config-file "$CONFIG_FILE" --lock-fd 9 --output json >/dev/null
}

if [ -n "$PUBLIC_RELEASE_DIR" ]; then
	# Preserve a retryable handoff until the signed baseline and projection are durable.
	record_completed_installation
	prerequisite_id=$(docker image inspect "$PREREQUISITE_IDENTITY" --format '{{.Id}}') || fail "could not resolve the installed prerequisite image identity"
	public_state finish --lock-fd "$LOCK_FD" --image "manager=$APP_IMAGE_ID" --image "tool_worker=$WORKER_IMAGE_ID" \
	 --image "sandbox_base=$BASE_IMAGE_ID" --image "sandbox_prerequisites=$prerequisite_id" || fail "could not record the installed public release"
	record_install_status complete "installation is ready"
fi

if [ "$ALREADY_CONFIGURED" -eq 0 ] && [ "$HANDOFF_STATE" = prepared ]; then
	bootstrap_generation=$BOOTSTRAP_GENERATION
	[ "$bootstrap_generation" -gt 0 ] || fail "installer bootstrap generation is unavailable; use an explicit bootstrap-reissue"
	progress "issuing the final owner handoff"
	bootstrap_json=$(compose exec -T --interactive=false pandbox /app/pandbox auth bootstrap-reissue --expected-generation "$bootstrap_generation" --output json)
	BOOTSTRAP_GENERATION=$(printf '%s' "$bootstrap_json" | sed -n 's/.*"bootstrap_generation":\([0-9][0-9]*\).*/\1/p')
	[ -n "$BOOTSTRAP_GENERATION" ] && [ "$BOOTSTRAP_GENERATION" -eq $((bootstrap_generation + 1)) ] || fail "final bootstrap generation could not be recorded"
	# Persist the monotonic handoff fact before exposing the one-time secret.
	# A crash after this point must require explicit reissue, never silently
	# replace the credential that may already have reached the operator.
	HANDOFF_STATE=handed_off
	HANDOFF_CREATED=1
	write_manifest_json
fi
if [ -z "$PUBLIC_RELEASE_DIR" ]; then
	record_completed_installation
	record_install_status complete "installation is ready"
fi

if [ "$OUTPUT" != json ]; then printf 'Logging: %s · delivery: %s\n' "$LOGGING_MODE" "$LOGGING_DELIVERY"; fi
if [ "$ALREADY_CONFIGURED" -eq 1 ]; then
	if [ "$OUTPUT" = json ]; then printf '{"status":"already_configured","url":"%s","username":"%s","source_sha":"%s","platform":"%s","manager_image_id":"%s","worker_image_id":"%s","sandbox_base_image_id":"%s"}\n' "$URL" "$USERNAME" "$SOURCE_SHA" "$TOOL_PLATFORM" "$APP_IMAGE_ID" "$WORKER_IMAGE_ID" "$BASE_IMAGE_ID" | jq -Mc --arg logging_mode "$LOGGING_MODE" --arg logging_delivery "$LOGGING_DELIVERY" --arg logging_environment "${GRAYLOG_ENV:-}" '. + {logging_mode:$logging_mode,logging_delivery:$logging_delivery,logging_environment:$logging_environment}'; else printf 'Pandbox is already configured.\nURL: %s\nUsername: %s\nSource: %s\nPlatform: %s\n' "$URL" "$USERNAME" "$SOURCE_SHA" "$TOOL_PLATFORM"; fi
elif [ "$HANDOFF_CREATED" -eq 0 ]; then
	if [ "$OUTPUT" = json ]; then printf '{"status":"handoff_pending","url":"%s","username":"%s","message":"Use the existing temporary password or run an explicit bootstrap-reissue."}\n' "$URL" "$USERNAME" | jq -Mc --arg logging_mode "$LOGGING_MODE" --arg logging_delivery "$LOGGING_DELIVERY" --arg logging_environment "${GRAYLOG_ENV:-}" '. + {logging_mode:$logging_mode,logging_delivery:$logging_delivery,logging_environment:$logging_environment}'; else printf 'Pandbox is installed and owner setup is pending.\nUse the existing temporary password or explicitly reissue it.\nURL: %s\nUsername: %s\n' "$URL" "$USERNAME"; fi
else
	temporary=$(printf '%s' "$bootstrap_json" | sed -n 's/.*"temporary_password":"\([^"]*\)".*/\1/p')
	expires=$(printf '%s' "$bootstrap_json" | sed -n 's/.*"expires_at":"\([^"]*\)".*/\1/p')
	[ -n "$temporary" ] && [ -n "$expires" ] || fail "bootstrap handoff could not be parsed"
	if [ "$OUTPUT" = json ]; then printf '{"status":"installed","url":"%s","username":"%s","temporary_password":"%s","expires_at":"%s","next_action":"set_password","source_sha":"%s","platform":"%s","manager_image_id":"%s","worker_image_id":"%s","sandbox_base_image_id":"%s"}\n' "$URL" "$USERNAME" "$temporary" "$expires" "$SOURCE_SHA" "$TOOL_PLATFORM" "$APP_IMAGE_ID" "$WORKER_IMAGE_ID" "$BASE_IMAGE_ID" | jq -Mc --arg logging_mode "$LOGGING_MODE" --arg logging_delivery "$LOGGING_DELIVERY" --arg logging_environment "${GRAYLOG_ENV:-}" '. + {logging_mode:$logging_mode,logging_delivery:$logging_delivery,logging_environment:$logging_environment}'; else printf 'Installation complete.\nURL: %s\nUsername: %s\nTemporary password: %s\nExpires at: %s\nSource: %s\nPlatform: %s\nSet your password in the browser.\n' "$URL" "$USERNAME" "$temporary" "$expires" "$SOURCE_SHA" "$TOOL_PLATFORM"; fi
fi
