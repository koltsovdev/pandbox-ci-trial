FROM node:22.22.2-bookworm-slim@sha256:9f6d5975c7dca860947d3915877f85607946403fc55349f39b4bc3688448bb6e AS build

RUN apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates curl g++ make patch python3 \
    && rm -rf /var/lib/apt/lists/*
WORKDIR /work
COPY runtime-agent/package.json runtime-agent/package-lock.json ./runtime-agent/
COPY web/package.json web/package-lock.json ./web/
RUN cd runtime-agent && npm ci --omit=dev --no-audit --no-fund \
    && cd ../web && npm ci --ignore-scripts --no-audit --no-fund
COPY runtime-agent/patches ./runtime-agent/patches
COPY runtime-agent/build-patched-xterm.sh ./runtime-agent/build-patched-xterm.sh
RUN cd runtime-agent && ./build-patched-xterm.sh all
RUN mkdir -p \
      /out/agent/@xterm/headless/lib-headless \
      /out/agent/@xterm/headless/typings \
      /out/agent/@xterm/addon-serialize/lib \
      /out/web/@xterm/xterm/lib \
      /out/web/@xterm/xterm/typings \
    && cp runtime-agent/node_modules/@xterm/headless/lib-headless/xterm-headless.js* /out/agent/@xterm/headless/lib-headless/ \
    && cp runtime-agent/node_modules/@xterm/headless/lib-headless/xterm-headless.mjs /out/agent/@xterm/headless/lib-headless/ \
    && cp runtime-agent/node_modules/@xterm/headless/typings/xterm-headless.d.ts /out/agent/@xterm/headless/typings/ \
    && cp runtime-agent/node_modules/@xterm/addon-serialize/lib/addon-serialize.js* /out/agent/@xterm/addon-serialize/lib/ \
    && cp web/node_modules/@xterm/xterm/lib/xterm.js* /out/web/@xterm/xterm/lib/ \
    && cp web/node_modules/@xterm/xterm/lib/xterm.mjs /out/web/@xterm/xterm/lib/ \
    && cp web/node_modules/@xterm/xterm/typings/xterm.d.ts /out/web/@xterm/xterm/typings/

FROM alpine:3.22.2@sha256:4bcff63911fcb4448bd4fdacec207030997caf25e9bea4045fa6c8c44de311d1
COPY --from=build /out /opt/pandbox/xterm
# Runtime shares the exact Node/platform/lock inputs already compiled above.
COPY --from=build /work/runtime-agent/node_modules /opt/pandbox/runtime-agent/node_modules
LABEL io.pandbox.artifact.kind="patched-xterm-v1"
