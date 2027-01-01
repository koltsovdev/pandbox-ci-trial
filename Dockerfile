ARG DOCKER_CLI_IMAGE=docker:29-cli@sha256:1a4c7cb63513f349bdad01fcc6e0f3f2f67d37b9da86f14dc0d4a0942eecda00
ARG WORKER_PREREQUISITE_IMAGE=worker-prerequisites
ARG NODE_IMAGE=node:22.22.2-alpine@sha256:8ea2348b068a9544dae7317b4f3aafcdc032df1647bb7d768a05a5cad1a7683f
ARG GO_ARTIFACT_IMAGE=pandbox-go-artifacts:local
ARG PANDBOX_REVISION=unknown
ARG PANDBOX_SOURCE=unknown
ARG PANDBOX_VERSION=dev
ARG XTERM_ARTIFACT_IMAGE=pandbox-xterm-artifacts:local
ARG WEB_ARTIFACT_IMAGE=pandbox-web-artifacts:local
ARG RUNTIME_IMAGE=pandbox-sandbox-base:local
FROM ${XTERM_ARTIFACT_IMAGE} AS xterm-artifacts
FROM ${GO_ARTIFACT_IMAGE} AS go-build
FROM ${WEB_ARTIFACT_IMAGE} AS web-artifacts
FROM ${NODE_IMAGE} AS web-deps
WORKDIR /src
COPY web/package.json web/package-lock.json ./web/
RUN cd web && npm ci
COPY --from=xterm-artifacts /opt/pandbox/xterm/web/@xterm/xterm ./web/node_modules/@xterm/xterm

FROM web-deps AS web-source
COPY web/src ./web/src
COPY web/public ./web/public
COPY web/index.html web/tsconfig*.json web/vite.config.ts ./web/

FROM web-source AS web-build
RUN cd web && npm run build

FROM alpine:3.22.2@sha256:4bcff63911fcb4448bd4fdacec207030997caf25e9bea4045fa6c8c44de311d1 AS web-artifact-output
COPY --from=web-build /src/web/dist /opt/pandbox/web
LABEL io.pandbox.artifact.kind="web-dist-v1"
LABEL io.pandbox.artifact.content="production-web"

FROM ${DOCKER_CLI_IMAGE} AS mise-binary
ARG TARGETARCH
RUN apk add --no-cache ca-certificates curl \
    && case "$TARGETARCH" in \
         amd64) asset=linux-x64-musl; checksum=9ad8d3d9fae9769bb9b388921934cebfa1f509d9ce74d7b4c6b05ac4313a867d ;; \
         arm64) asset=linux-arm64-musl; checksum=8ec6b648184928d8d48a43af445d2a781897cf4c4d508442b4ddd3392abb11c9 ;; \
         *) echo "unsupported mise platform: $TARGETARCH" >&2; exit 1 ;; \
       esac \
    && curl -fL --retry 3 "https://github.com/jdx/mise/releases/download/v2026.9.16/mise-v2026.9.16-$asset" -o /usr/local/bin/mise \
    && echo "$checksum  /usr/local/bin/mise" | sha256sum -c - \
    && chmod 0755 /usr/local/bin/mise

FROM ${DOCKER_CLI_IMAGE} AS worker-prerequisites
RUN apk add --no-cache bash ca-certificates nodejs npm \
    && mkdir -p /opt/pandbox/mise-cache \
    && chmod 0700 /opt/pandbox/mise-cache
COPY --from=mise-binary /usr/local/bin/mise /usr/local/bin/mise

# Both images seed the private subdirectory on first use of the IPC volume.
# Its ownership is independent of the Engine's ownership of the volume root.
FROM alpine:3.22.2@sha256:4bcff63911fcb4448bd4fdacec207030997caf25e9bea4045fa6c8c44de311d1 AS probe-ipc
RUN mkdir -p /ipc/probe && chown 65532:65532 /ipc/probe && chmod 0700 /ipc/probe

FROM ${WORKER_PREREQUISITE_IMAGE} AS tool-worker
# Keep both copies independent so BuildKit can reuse the registry base layers
# without downloading and unpacking the worker toolchain to seed an empty dir.
COPY --link --from=probe-ipc /ipc/ /var/lib/pandbox/ipc/
COPY --link --from=go-build /opt/pandbox/go/pandbox-tool-worker /usr/local/bin/pandbox-tool-worker
ARG PANDBOX_REVISION PANDBOX_SOURCE PANDBOX_VERSION
LABEL org.opencontainers.image.revision=$PANDBOX_REVISION \
      org.opencontainers.image.source=$PANDBOX_SOURCE \
      org.opencontainers.image.version=$PANDBOX_VERSION \
      io.pandbox.environment-probe-ipc=true \
      io.pandbox.install.defaults=v1
ENTRYPOINT ["/usr/local/bin/pandbox-tool-worker"]

FROM ${WORKER_PREREQUISITE_IMAGE} AS tool-worker-test
RUN apk add --no-cache jq
COPY deploy/source-build.sh deploy/release-assets.sh /opt/pandbox/installer-source/
COPY --link --from=go-build /opt/pandbox/go/pandbox-tool-worker-test /usr/local/bin/pandbox-tool-worker-test
ENTRYPOINT ["/usr/local/bin/pandbox-tool-worker-test"]

FROM ${WORKER_PREREQUISITE_IMAGE} AS e2e-test
COPY --link --from=go-build /opt/pandbox/go/pandbox-e2e-test /usr/local/bin/pandbox-e2e-test
COPY --link --from=go-build /opt/pandbox/go/pandbox-runtime-test /usr/local/bin/pandbox-runtime-test
COPY --link --from=go-build /opt/pandbox/go/pandbox-mongodb-test /usr/local/bin/pandbox-mongodb-test
ENTRYPOINT ["/usr/local/bin/pandbox-e2e-test"]

FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab AS pandbox
ARG PANDBOX_REVISION PANDBOX_SOURCE PANDBOX_VERSION
LABEL org.opencontainers.image.revision=$PANDBOX_REVISION \
      org.opencontainers.image.source=$PANDBOX_SOURCE \
      org.opencontainers.image.version=$PANDBOX_VERSION \
      io.pandbox.tool-unit.mode=volumes-v1 \
      io.pandbox.install.defaults=v1 \
      io.pandbox.sandbox-pool=true \
      io.pandbox.sandbox-slice=true
WORKDIR /app
COPY --from=probe-ipc /ipc/ /var/lib/pandbox/ipc/
COPY --link --from=go-build /opt/pandbox/go/pandbox /app/pandbox
COPY --link --from=web-artifacts /opt/pandbox/web /app/web
ENV PANDBOX_LISTEN_ADDR=0.0.0.0:8080 \
	PANDBOX_WEB_DIR=/app/web
EXPOSE 8080
HEALTHCHECK --interval=5s --timeout=2s --retries=10 CMD ["/app/pandbox", "healthcheck"]
ENTRYPOINT ["/app/pandbox"]
