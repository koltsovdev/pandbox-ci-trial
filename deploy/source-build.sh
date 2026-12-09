#!/usr/bin/env bash
# One installer-owned source graph. Native OCI outputs carry local parents to
# an explicit container builder; the Engine still receives the ordinary image.
source "$(dirname -- "${BASH_SOURCE[0]}")/release-assets.sh"
PANDBOX_SOURCE_CONTEXTS=()
PANDBOX_SOURCE_LAYOUT_INDEX=0

pandbox_source_build_tag() {
 local previous= argument
 PANDBOX_SOURCE_CURRENT_TAG=
 for argument in "$@"; do
  if [[ "$previous" == -t || "$previous" == --tag ]]; then
   [[ -z "$PANDBOX_SOURCE_CURRENT_TAG" ]] || return 2
   PANDBOX_SOURCE_CURRENT_TAG=$argument
  fi
  previous=$argument
 done
 [[ -n "$PANDBOX_SOURCE_CURRENT_TAG" ]]
}

pandbox_source_build_command() {
 PANDBOX_SOURCE_CURRENT_LAYOUT=
 PANDBOX_SOURCE_COMMAND=("$1" --context "$PINNED_DOCKER_CONTEXT" "${@:2}")
 [[ -n "${SOURCE_BUILDER:-}" && "$1 ${2:-}" == 'docker build' ]] || return 0
 pandbox_source_build_tag "${@:3}" || return
 PANDBOX_SOURCE_CURRENT_LAYOUT="$SOURCE_TEMP/oci-layout-$PANDBOX_SOURCE_LAYOUT_INDEX"
 PANDBOX_SOURCE_LAYOUT_INDEX=$((PANDBOX_SOURCE_LAYOUT_INDEX+1))
 local context destination=${PANDBOX_SOURCE_CURRENT_LAYOUT//\"/\"\"}
 PANDBOX_SOURCE_COMMAND=(docker --context "$PINNED_DOCKER_CONTEXT" buildx build --builder "$SOURCE_BUILDER" --output type=docker --output "type=oci,\"dest=$destination\",tar=false")
 for context in ${PANDBOX_SOURCE_CONTEXTS[@]+"${PANDBOX_SOURCE_CONTEXTS[@]}"}; do PANDBOX_SOURCE_COMMAND+=(--build-context "$context"); done
 PANDBOX_SOURCE_COMMAND+=("${@:3}")
}

pandbox_source_build_record() {
 [[ -n "$PANDBOX_SOURCE_CURRENT_LAYOUT" ]] || return 0
 local layout=$PANDBOX_SOURCE_CURRENT_LAYOUT digest blob observed
 [[ -f "$layout/index.json" && ! -L "$layout/index.json" && -f "$layout/oci-layout" ]] || return 1
 digest=$(jq -er 'select(.schemaVersion==2) | .manifests | select(length==1) | .[0].digest | select(test("^sha256:[0-9a-f]{64}$"))' "$layout/index.json") || return
 blob="$layout/blobs/sha256/${digest#sha256:}"
 [[ -f "$blob" && ! -L "$blob" ]] || return 1
 observed=$(pandbox_sha256 "$blob" | awk '{print $1}') || return
 [[ "$observed" == "${digest#sha256:}" ]] || return 1
 PANDBOX_SOURCE_CONTEXTS+=("$PANDBOX_SOURCE_CURRENT_TAG=oci-layout://$layout@$digest")
}
