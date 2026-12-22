ARG GO_ENV_IMAGE=golang:1.26.12@sha256:805f66418d40714e1e2d270cf9f67d6e5e058bb059f0a39d3e51e924b27e33a8
ARG GO_COMPILER_ARCHIVE_IMAGE=${GO_ENV_IMAGE}
ARG GO_PRODUCT_STAGE=build
FROM ${GO_COMPILER_ARCHIVE_IMAGE} AS compiler-archives
RUN mkdir -p /root/.cache/go-build
FROM ${GO_ENV_IMAGE} AS helpers
WORKDIR /src
ENV GOMAXPROCS=2 GOFLAGS=-p=2
RUN test "$(go env GOVERSION)" = go1.26.12
COPY go.mod go.sum ./
COPY gelftransport/ gelftransport/
RUN go mod download
# Runtime needs only these four helpers, not the API/Mongo test binaries.
COPY cmd/pandbox-supervisor/ cmd/pandbox-supervisor/
COPY cmd/pandbox-runtime-bridge/ cmd/pandbox-runtime-bridge/
COPY cmd/pandbox-cgroup-probe/ cmd/pandbox-cgroup-probe/
COPY cmd/pandbox-workspace-init/ cmd/pandbox-workspace-init/
COPY internal/resourcegroup/ internal/resourcegroup/
COPY internal/runtimewire/ internal/runtimewire/
COPY internal/processpolicy/ internal/processpolicy/
COPY internal/supervisor/ internal/supervisor/
COPY internal/workspaceinit/ internal/workspaceinit/
# Restore the optional compiler data before compiling helpers, so both helpers
# and acceptance binaries reuse it. Restoring only in the later build stage
# left every new revision's helper compilation without its package cache.
RUN --mount=type=bind,from=compiler-archives,source=/root/.cache/go-build,target=/compiler-cache \
    archive_started=$(date +%s) \
    && mkdir -p /root/.cache/go-build \
    && cp -an /compiler-cache/. /root/.cache/go-build/ \
    && helper_started=$(date +%s) \
    && CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags='-s -w' -o /out/ ./cmd/pandbox-supervisor ./cmd/pandbox-runtime-bridge ./cmd/pandbox-cgroup-probe ./cmd/pandbox-workspace-init \
    && printf 'GO_HELPER_PHASE archive_copy_seconds=%s build_seconds=%s\n' "$((helper_started-archive_started))" "$(( $(date +%s)-helper_started ))"

FROM helpers AS product-source
COPY cmd/ cmd/
COPY internal/ internal/
COPY runtime-agent/diagnostics.go runtime-agent/diagnostics.go
COPY runtime-agent/src/periodic-snapshot-limit.json runtime-agent/src/periodic-snapshot-limit.json
COPY runtime-agent/src/failure-diagnostics.mjs runtime-agent/src/failure-diagnostics.mjs
COPY runtime-agent/src/probe-failure-loader.mjs runtime-agent/src/probe-failure-loader.mjs
COPY runtime-agent/src/project-preparation.mjs runtime-agent/src/project-preparation.mjs
COPY runtime-agent/src/environment-context.mjs runtime-agent/src/environment-context.mjs
COPY runtime-agent/src/claude-capability-probe.mjs runtime-agent/src/claude-capability-probe.mjs
COPY runtime-agent/src/claude-probe-process.mjs runtime-agent/src/claude-probe-process.mjs
COPY runtime-agent/src/claude-probe-cleanup.mjs runtime-agent/src/claude-probe-cleanup.mjs
COPY runtime-agent/src/claude-provider-fixture.mjs runtime-agent/src/claude-provider-fixture.mjs
COPY runtime-agent/src/claude-tui-probe.mjs runtime-agent/src/claude-tui-probe.mjs
COPY runtime-agent/src/claude-probe-timeout.mjs runtime-agent/src/claude-probe-timeout.mjs
FROM product-source AS build
# Test binaries share the product compiler flags/cache and omit DWARF; runtime
# stack traces remain available. Avoid compiling the same dependencies twice
# and transporting debug sections in each required Docker consumer.
RUN CGO_ENABLED=0 GOOS=linux go test -c -trimpath -ldflags='-s -w' -tags=toolintegration -o /out/pandbox-tool-worker-test ./internal/tools \
    && CGO_ENABLED=0 GOOS=linux go test -c -trimpath -ldflags='-s -w' -tags=e2e -o /out/pandbox-e2e-test ./internal/httpapi \
    && CGO_ENABLED=0 GOOS=linux go test -c -trimpath -ldflags='-s -w' -tags=dockerintegration -o /out/pandbox-runtime-test ./internal/runtime/docker \
    && CGO_ENABLED=0 GOOS=linux go test -c -trimpath -ldflags='-s -w' -tags=integration -o /out/pandbox-mongodb-test ./internal/store/mongodb

# Compile/test inputs above are reusable across unrelated commits. Only these
# two application links occur once, with the current revision; cached outputs
# cannot lie about it. The reusable stage needs only helpers and test binaries.
FROM ${GO_PRODUCT_STAGE} AS revision
ARG PANDBOX_REVISION=unknown
ARG PANDBOX_SOURCE=unknown
ARG PANDBOX_VERSION=dev
# One bounded Go build graph shares package loading/compilation between both
# metadata-sensitive targets; GOFLAGS=-p=2 still bounds the active work. Each
# binary retains the same current revision/source/version linker flags.
RUN CGO_ENABLED=0 GOOS=linux go build -buildvcs=false -trimpath -ldflags="-s -w -X github.com/koltsovdev/pandbox/internal/buildinfo.Revision=${PANDBOX_REVISION} -X github.com/koltsovdev/pandbox/internal/buildinfo.Source=${PANDBOX_SOURCE} -X github.com/koltsovdev/pandbox/internal/buildinfo.Version=${PANDBOX_VERSION}" -o /out/ ./cmd/pandbox ./cmd/pandbox-tool-worker
RUN for binary in pandbox pandbox-tool-worker; do \
        identity=$("/out/$binary" version --output=json) \
        && printf '%s\n' "$identity" | grep -F "\"revision\":\"$PANDBOX_REVISION\"" \
        && printf '%s\n' "$identity" | grep -F "\"source\":\"$PANDBOX_SOURCE\"" \
        && printf '%s\n' "$identity" | grep -F "\"version\":\"$PANDBOX_VERSION\"" || exit 1; \
    done

FROM alpine:3.22.2@sha256:4bcff63911fcb4448bd4fdacec207030997caf25e9bea4045fa6c8c44de311d1 AS runtime-helpers
COPY --from=helpers /out/ /opt/pandbox/go/
LABEL io.pandbox.artifact.kind="go-runtime-helpers-v1"

# Native release publication shares the exact product link above without
# compiling the Linux acceptance executables for a second architecture.
FROM runtime-helpers AS production-artifacts
COPY --from=revision /out/pandbox /out/pandbox-tool-worker /opt/pandbox/go/
ARG PANDBOX_REVISION PANDBOX_SOURCE PANDBOX_VERSION
LABEL org.opencontainers.image.revision=$PANDBOX_REVISION \
      org.opencontainers.image.source=$PANDBOX_SOURCE \
      org.opencontainers.image.version=$PANDBOX_VERSION

FROM alpine:3.22.2@sha256:4bcff63911fcb4448bd4fdacec207030997caf25e9bea4045fa6c8c44de311d1 AS artifacts
# Stable helpers/test binaries retain their own layer when only buildinfo changes.
# Copying all /out together repacks the unchanged test payload on every revision.
COPY --link --from=build /out/pandbox-supervisor /out/pandbox-runtime-bridge /out/pandbox-cgroup-probe /out/pandbox-workspace-init /out/pandbox-tool-worker-test /out/pandbox-e2e-test /out/pandbox-runtime-test /out/pandbox-mongodb-test /opt/pandbox/go/
COPY --from=revision /out/pandbox /out/pandbox-tool-worker /opt/pandbox/go/
ARG PANDBOX_REVISION PANDBOX_SOURCE PANDBOX_VERSION
LABEL io.pandbox.artifact.kind="go-binaries-v1" \
      org.opencontainers.image.revision=$PANDBOX_REVISION \
      org.opencontainers.image.source=$PANDBOX_SOURCE \
      org.opencontainers.image.version=$PANDBOX_VERSION

# Export once the downloads are ready. The runner can verify this pair
# independently of the remaining release targets, even after a timeout.
FROM helpers AS module-archive
ARG PANDBOX_MODULE_KEY
RUN tar -C /go/pkg/mod/cache/download -cf /modules.tar . \
    && digest=$(sha256sum /modules.tar) \
    && printf '%s %s\n' "$PANDBOX_MODULE_KEY" "${digest%% *}" > /modules.sum

FROM scratch AS module-downloads
COPY --from=module-archive /modules.tar /modules.sum /

# Only reusable compiler data crosses source revisions. Never retain the full
# previous compiler filesystem (SDK, source tree and acceptance executables).
FROM alpine:3.22.2@sha256:4bcff63911fcb4448bd4fdacec207030997caf25e9bea4045fa6c8c44de311d1 AS compiler-output
COPY --from=build /root/.cache/go-build/ /root/.cache/go-build/

FROM artifacts AS final
