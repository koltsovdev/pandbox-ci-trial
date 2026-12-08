#!/bin/sh

# Shared source-build graph. It is sourced by both the local entrypoint and the
# installer so the installer keeps direct ownership of every child process.
pandbox_build_run() {
	if [ -n "${PANDBOX_BUILD_RUNNER:-}" ]; then
		"$PANDBOX_BUILD_RUNNER" "$@"
	else
		"$@"
	fi
}

# Return a non-secret, stable source identifier suitable for OCI labels and
# embedded build metadata. Git remotes may contain deploy credentials in
# userinfo, query parameters, or fragments; none of those may cross the Docker
# build boundary.
pandbox_normalize_provenance_url() {
	provenance_url=${1:-}
	case "$provenance_url" in
		unknown) printf '%s\n' unknown; return ;;
		''|*[[:space:]]*) printf '%s\n' local; return ;;
	esac
	provenance_url=${provenance_url%%#*}
	provenance_url=${provenance_url%%\?*}
	case "$provenance_url" in
		http://*|https://*|ssh://*)
			printf '%s\n' "$provenance_url" | sed -E 's#^([a-z]+://)[^/]*@#\1#'
			;;
		git://*) printf '%s\n' "$provenance_url" ;;
		*@*:*)
			host_path=${provenance_url#*@}
			host=${host_path%%:*}
			path=${host_path#*:}
			if [ -z "$host" ] || [ -z "$path" ]; then
				printf '%s\n' local
			else
				printf 'ssh://%s/%s\n' "$host" "$path"
			fi
			;;
		*) printf '%s\n' local ;;
	esac
}

# Immutable input lookup is local first. A successful lookup must still prove
# content and platform; a resident tag or unrelated digest is not a cache hit.
pandbox_require_immutable_input() {
	immutable_input=$1
	printf '%s' "$immutable_input" | grep -Eq '^[A-Za-z0-9][A-Za-z0-9._:/-]*@sha256:[0-9a-f]{64}$' || {
		printf 'build input must be an immutable registry reference\n' >&2; return 2;
	}
	input_format='{{.Id}}
{{.Os}}/{{.Architecture}}{{range .RepoDigests}}
{{.}}{{end}}'
	if ! input_metadata=$(pandbox_build_run docker image inspect "$immutable_input" --format "$input_format" 2>/dev/null); then
		pandbox_build_run docker pull --platform "$PANDBOX_BUILD_PLATFORM" "$immutable_input" || return
		input_metadata=$(pandbox_build_run docker image inspect "$immutable_input" --format "$input_format") || return
	fi
	input_id=$(printf '%s\n' "$input_metadata" | sed -n '1p')
	input_platform=$(printf '%s\n' "$input_metadata" | sed -n '2p')
	printf '%s' "$input_id" | grep -Eq '^sha256:[0-9a-f]{64}$' || { printf 'invalid prepared image identity\n' >&2; return 2; }
	[ "$input_platform" = "$PANDBOX_BUILD_PLATFORM" ] || { printf 'prepared image platform mismatch\n' >&2; return 2; }
	# Docker may normalize a short repository name. The exact immutable lookup
	# above and recorded manifest digest must agree independently of that alias.
	input_digest=${immutable_input##*@}
	printf '%s\n' "$input_metadata" | sed '1,2d' | grep -Eq "@${input_digest}$" || {
		printf 'prepared image manifest digest mismatch\n' >&2; return 2;
	}
}

pandbox_build_local_images() {
	build_root=${1:-$(pwd)}
	: "${PANDBOX_BUILD_PLATFORM:?set PANDBOX_BUILD_PLATFORM from Docker Server metadata}"
	: "${PANDBOX_BUILD_REVISION:?set PANDBOX_BUILD_REVISION}"
	: "${PANDBOX_BUILD_SOURCE:?set PANDBOX_BUILD_SOURCE}"
	PANDBOX_BUILD_SOURCE=$(pandbox_normalize_provenance_url "$PANDBOX_BUILD_SOURCE")
	: "${PANDBOX_BUILD_VERSION:=$PANDBOX_BUILD_REVISION}"
	: "${PANDBOX_XTERM_ARTIFACT_IMAGE:=pandbox-xterm-artifacts:local}"
	: "${PANDBOX_GO_ARTIFACT_IMAGE:=pandbox-go-artifacts:local}"
	: "${PANDBOX_WEB_ARTIFACT_IMAGE:=pandbox-web-artifacts:local}"
	: "${PANDBOX_APP_IMAGE:=pandbox:local}"
	: "${PANDBOX_WORKER_IMAGE:=pandbox-tool-worker:local}"
	: "${PANDBOX_BASE_IMAGE:=pandbox-sandbox-base:dev}"
	: "${PANDBOX_PREREQUISITE_IMAGE:=pandbox-sandbox-prerequisites:local}"
	: "${SOURCE_DATE_EPOCH:=$(date +%s)}"
	prepared_go=${PANDBOX_BUILD_PREPARED_GO:-${PANDBOX_BUILD_PREPARED_INPUTS:-0}}
	prepared_xterm=${PANDBOX_BUILD_PREPARED_XTERM:-${PANDBOX_BUILD_PREPARED_INPUTS:-0}}
	prepared_web=${PANDBOX_BUILD_PREPARED_WEB:-${PANDBOX_BUILD_PREPARED_INPUTS:-0}}
	for prepared in "$prepared_go" "$prepared_xterm" "$prepared_web"; do
		case "$prepared" in 0|1) ;; *) echo 'invalid prepared source component' >&2; return 2 ;; esac
	done
	case "${PANDBOX_BUILD_NO_CACHE-0}" in 0|1) ;; *) printf 'PANDBOX_BUILD_NO_CACHE must be 0 or 1\n' >&2; return 2 ;; esac
	if [ "${PANDBOX_BUILD_NO_CACHE:-0}" = 1 ]; then
		[ "$prepared_go$prepared_xterm$prepared_web" = 111 ] || { echo 'uncached assembly requires every compilation input'; return 2; }
		# Forced assembly never invalidates a compiler or dependency stage.
		# All expensive inputs must be immutable external images first.
		[ "${PANDBOX_BUILD_PREPARED_INPUTS:-0}" = 1 ] || { printf 'uncached assembly requires prepared compilation inputs\n' >&2; return 2; }
		for input in "$PANDBOX_XTERM_ARTIFACT_IMAGE" "$PANDBOX_GO_ARTIFACT_IMAGE" "$PANDBOX_WEB_ARTIFACT_IMAGE" "$PANDBOX_PREREQUISITE_IMAGE" "${PANDBOX_WORKER_PREREQUISITE_IMAGE:-}"; do
			pandbox_require_immutable_input "$input" || return
		done
	fi

	case "$PANDBOX_BUILD_PLATFORM" in
		linux/amd64) target_arch=amd64 ;;
		linux/arm64) target_arch=arm64 ;;
		*) printf 'unsupported Docker build platform: %s\n' "$PANDBOX_BUILD_PLATFORM" >&2; return 2 ;;
	esac

	if [ "$prepared_go" = 1 ]; then
		pandbox_require_immutable_input "$PANDBOX_GO_ARTIFACT_IMAGE" || return
		actual_revision=$(pandbox_build_run docker image inspect "$PANDBOX_GO_ARTIFACT_IMAGE" --format '{{index .Config.Labels "org.opencontainers.image.revision"}}')
		[ "$actual_revision" = "$PANDBOX_BUILD_REVISION" ] || { echo 'prepared compilation source mismatch' >&2; return 2; }
	fi
	if [ "$prepared_xterm" = 1 ]; then
		pandbox_require_immutable_input "$PANDBOX_XTERM_ARTIFACT_IMAGE" || return
	else
	pandbox_build_run docker build --provenance=false --platform "$PANDBOX_BUILD_PLATFORM" --build-arg "TARGETARCH=$target_arch" \
		-f "$build_root/images/xterm-artifacts/Dockerfile" -t "$PANDBOX_XTERM_ARTIFACT_IMAGE" "$build_root"
	fi
	if [ "$prepared_go" = 0 ]; then
	# Optional immutable compiler inputs contain dependencies/Go archives only.
	# The ordinary recipe compiles current sources and links current metadata.
	# Installation and local product images only copy the release executables.
	set --
	if [ -n "${PANDBOX_GO_ENVIRONMENT_IMAGE:-}" ]; then
		pandbox_require_immutable_input "$PANDBOX_GO_ENVIRONMENT_IMAGE" || return
		set -- "$@" --build-arg "GO_ENV_IMAGE=$PANDBOX_GO_ENVIRONMENT_IMAGE"
	fi
	if [ -n "${PANDBOX_GO_COMPILER_ARCHIVE_IMAGE:-}" ]; then
		pandbox_require_immutable_input "$PANDBOX_GO_COMPILER_ARCHIVE_IMAGE" || return
		set -- "$@" --build-arg "GO_COMPILER_ARCHIVE_IMAGE=$PANDBOX_GO_COMPILER_ARCHIVE_IMAGE"
	fi
	pandbox_build_run docker build --provenance=false --platform "$PANDBOX_BUILD_PLATFORM" --build-arg "TARGETARCH=$target_arch" \
		"$@" \
		-f "$build_root/images/go-artifacts/Dockerfile" \
		--target production-artifacts --build-arg GO_PRODUCT_STAGE=product-source \
		--label "org.opencontainers.image.revision=$PANDBOX_BUILD_REVISION" \
		--label "org.opencontainers.image.source=$PANDBOX_BUILD_SOURCE" \
		--label "org.opencontainers.image.version=$PANDBOX_BUILD_VERSION" \
		--build-arg "SOURCE_DATE_EPOCH=$SOURCE_DATE_EPOCH" \
		--build-arg "PANDBOX_REVISION=$PANDBOX_BUILD_REVISION" \
		--build-arg "PANDBOX_SOURCE=$PANDBOX_BUILD_SOURCE" \
		--build-arg "PANDBOX_VERSION=$PANDBOX_BUILD_VERSION" \
		-t "$PANDBOX_GO_ARTIFACT_IMAGE" "$build_root"
	fi
	if [ "$prepared_web" = 1 ]; then
		pandbox_require_immutable_input "$PANDBOX_WEB_ARTIFACT_IMAGE" || return
	else
	pandbox_build_run docker build --provenance=false --platform "$PANDBOX_BUILD_PLATFORM" --build-arg "TARGETARCH=$target_arch" \
		--target web-artifact-output --build-arg "XTERM_ARTIFACT_IMAGE=$PANDBOX_XTERM_ARTIFACT_IMAGE" \
		-t "$PANDBOX_WEB_ARTIFACT_IMAGE" "$build_root"
	fi
	pandbox_build_product "$PANDBOX_APP_IMAGE" '' "$build_root" \
		--build-arg "WEB_ARTIFACT_IMAGE=$PANDBOX_WEB_ARTIFACT_IMAGE"
	if [ -n "${PANDBOX_WORKER_PREREQUISITE_IMAGE:-}" ]; then
		pandbox_require_immutable_input "$PANDBOX_WORKER_PREREQUISITE_IMAGE" || return
		pandbox_build_product "$PANDBOX_WORKER_IMAGE" tool-worker "$build_root" --build-arg "WORKER_PREREQUISITE_IMAGE=$PANDBOX_WORKER_PREREQUISITE_IMAGE"
	else
		pandbox_build_product "$PANDBOX_WORKER_IMAGE" tool-worker "$build_root"
	fi
	# Freeze the independent prerequisite stage on this Engine. Its immutable
	# local identity remains usable without requiring a source-build registry.
	case "$PANDBOX_PREREQUISITE_IMAGE" in
		*@sha256:*) pandbox_require_immutable_input "$PANDBOX_PREREQUISITE_IMAGE" || return ;;
		*)
	pandbox_build_run docker build --provenance=false --sbom=false --output type=docker,rewrite-timestamp=true \
		--platform "$PANDBOX_BUILD_PLATFORM" --build-arg "TARGETARCH=$target_arch" --build-arg SOURCE_DATE_EPOCH=0 \
		-f "$build_root/images/sandbox-base/Dockerfile" --target prerequisites \
		-t "$PANDBOX_PREREQUISITE_IMAGE" "$build_root"
		;;
	esac
	prerequisite_id=$(pandbox_build_run docker image inspect "$PANDBOX_PREREQUISITE_IMAGE" --format '{{.Id}}')
	printf '%s' "$prerequisite_id" | grep -Eq '^sha256:[0-9a-f]{64}$' || { printf 'invalid local prerequisite image identity\n' >&2; return 2; }
	prerequisite_platform=$(pandbox_build_run docker image inspect "$prerequisite_id" --format '{{.Os}}/{{.Architecture}}')
	[ "$prerequisite_platform" = "$PANDBOX_BUILD_PLATFORM" ] || { printf 'prerequisite platform mismatch\n' >&2; return 2; }
	pandbox_build_product "$PANDBOX_BASE_IMAGE" runtime "$build_root" \
		--build-arg "PREREQUISITE_IMAGE=$PANDBOX_PREREQUISITE_IMAGE" --build-arg "PREREQUISITE_DIGEST=$prerequisite_id"
}

pandbox_build_product() {
	product_image=$1 product_target=$2 product_root=$3
	shift 3
	set -- docker build --provenance=false --platform "$PANDBOX_BUILD_PLATFORM" --build-arg "TARGETARCH=$target_arch" \
		--build-arg "PANDBOX_SOURCE=$PANDBOX_BUILD_SOURCE" \
		--build-arg "GO_ARTIFACT_IMAGE=$PANDBOX_GO_ARTIFACT_IMAGE" "$@"
	case "$product_target" in
		runtime)
			# Fix the image history and copied/generated file timestamps even
			# when the source checkout or build cache has different mtimes.
			set -- "$@" --sbom=false --output type=docker,rewrite-timestamp=true \
				--build-arg SOURCE_DATE_EPOCH=0 \
				--build-arg "XTERM_ARTIFACT_IMAGE=$PANDBOX_XTERM_ARTIFACT_IMAGE" \
				-f "$product_root/images/sandbox-base/Dockerfile"
			;;
		''|tool-worker)
			set -- "$@" \
				--label "org.opencontainers.image.revision=$PANDBOX_BUILD_REVISION" \
				--label "org.opencontainers.image.source=$PANDBOX_BUILD_SOURCE" \
				--label "org.opencontainers.image.version=$PANDBOX_BUILD_VERSION" \
				--build-arg "SOURCE_DATE_EPOCH=$SOURCE_DATE_EPOCH" \
				--build-arg "PANDBOX_REVISION=$PANDBOX_BUILD_REVISION" \
				--build-arg "PANDBOX_VERSION=$PANDBOX_BUILD_VERSION"
			if [ "$product_target" = tool-worker ]; then set -- "$@" --target tool-worker; fi
			;;
		*) return 2 ;;
	esac
	if [ "${PANDBOX_BUILD_NO_CACHE:-0}" = 1 ]; then set -- "$@" --no-cache; fi
	pandbox_build_run "$@" -t "$product_image" "$product_root"
}
