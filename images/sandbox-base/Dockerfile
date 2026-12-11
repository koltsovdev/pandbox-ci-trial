ARG PREREQUISITE_IMAGE=prerequisites
ARG GO_ARTIFACT_IMAGE=pandbox-go-artifacts:local
ARG BASE_IMAGE=node:22.22.2-bookworm-slim@sha256:9f6d5975c7dca860947d3915877f85607946403fc55349f39b4bc3688448bb6e
ARG PANDBOX_SOURCE=unknown
ARG XTERM_ARTIFACT_IMAGE=pandbox-xterm-artifacts:local

FROM ${XTERM_ARTIFACT_IMAGE} AS xterm-artifacts
FROM ${GO_ARTIFACT_IMAGE} AS go-artifacts

FROM ${BASE_IMAGE} AS prerequisites

# Runtime programs are immutable image content and must be executable by UID
# 1000 payloads launched through the root supervisor. Durable agent state stays
# private under /var/lib/pandbox-runtime.
RUN apt-get update \
	&& apt-get install -y --no-install-recommends bash bubblewrap build-essential ca-certificates curl git less libatomic1 openssh-client procps ripgrep tmux util-linux vim \
	&& chmod u+s /usr/bin/bwrap \
    && sed -i -e 's/^node:/sandbox:/' -e 's#:/home/node:#:/home/sandbox:#' /etc/passwd \
    && sed -i 's/^node:/sandbox:/' /etc/group \
    && sed -i 's/^node:/sandbox:/' /etc/shadow \
    && mkdir -p /workspace/attachments /workspace/repo /workspace/.pandbox-tmp /home/sandbox/.codex /home/sandbox/.claude /home/sandbox/.config/glab-cli /home/sandbox/.config/gh /opt/pandbox/environment /opt/pandbox/tools/bin /opt/pandbox/runtime/bin /var/lib/pandbox-runtime /var/cache/pandbox/npm /run/pandbox \
    && chown -R sandbox:sandbox /workspace /home/sandbox /opt/pandbox/tools \
    && chown sandbox:sandbox /var/cache/pandbox/npm \
    && chmod 0700 /var/cache/pandbox/npm \
    && chmod 0700 /home/sandbox/.claude \
    && chmod 0700 /workspace/.pandbox-tmp \
    && chown -R root:root /opt/pandbox/environment /opt/pandbox/runtime /var/lib/pandbox-runtime \
    && chmod 0755 /opt/pandbox/environment /run/pandbox \
    && chmod 0755 /opt/pandbox/runtime /opt/pandbox/runtime/bin \
    && chmod 0700 /var/lib/pandbox-runtime \
	&& npm exec --yes --package playwright@1.58.2 -- playwright install-deps chromium \
	&& rm -rf /var/lib/apt/lists/* /root/.npm

FROM ${PREREQUISITE_IMAGE}

COPY --from=go-artifacts /opt/pandbox/go/pandbox-supervisor /opt/pandbox/runtime/bin/pandbox-supervisor
COPY --from=go-artifacts /opt/pandbox/go/pandbox-runtime-bridge /opt/pandbox/runtime/bin/pandbox-runtime-bridge
COPY --from=go-artifacts /opt/pandbox/go/pandbox-cgroup-probe /opt/pandbox/runtime/bin/pandbox-cgroup-probe
COPY --from=go-artifacts /opt/pandbox/go/pandbox-workspace-init /opt/pandbox/runtime/bin/pandbox-workspace-init
COPY images/sandbox-base/pandbox-codex-launch /opt/pandbox/runtime/bin/pandbox-codex-launch
COPY images/sandbox-base/pandbox-claude-launch /opt/pandbox/runtime/bin/pandbox-claude-launch
RUN chmod 0755 /opt/pandbox/runtime/bin/pandbox-codex-launch /opt/pandbox/runtime/bin/pandbox-claude-launch
COPY --from=xterm-artifacts /opt/pandbox/runtime-agent/node_modules /opt/pandbox/runtime/node_modules
COPY runtime-agent/src /opt/pandbox/runtime
COPY images/sandbox-base/claude-managed-settings.json /etc/claude-code/managed-settings.json
COPY --from=go-artifacts /opt/pandbox/go/pandbox-supervisor /opt/pandbox/runtime/bin/bash
COPY internal/processpolicy/trusted-environment.json /opt/pandbox/runtime/
COPY internal/runtime/current-contract.json internal/runtime/auth-owner-contract.json internal/runtime/process-contract.json /opt/pandbox/runtime/
COPY images/sandbox-base/process-profile.json /opt/pandbox/runtime/process-profile.json
COPY internal/tools/workspace_verify.mjs /opt/pandbox/runtime/workspace-verify.mjs
COPY internal/tools/workspace_activation.mjs /opt/pandbox/runtime/workspace-activation.mjs
COPY images/sandbox-base/pandbox-tools.sh /etc/profile.d/pandbox-tools.sh
RUN chmod -R a+rX /opt/pandbox/runtime \
    && chmod -R go-w /opt/pandbox/runtime \
    && chmod 0755 /opt/pandbox/runtime/bin/bash \
    && sed -i '/^sandbox:/s#:[^:]*$#:/opt/pandbox/runtime/bin/bash#' /etc/passwd \
    && /usr/local/bin/node /opt/pandbox/runtime/workspace-activation.mjs /opt/pandbox/runtime/process-profile.json /opt/pandbox/runtime/process-profile.sh \
    && chown root:root /opt/pandbox/runtime/process-profile.json \
    && chmod 0444 /opt/pandbox/runtime/process-profile.json \
    && chown root:root /etc/profile.d/pandbox-tools.sh \
    && chmod 0444 /etc/profile.d/pandbox-tools.sh

USER sandbox
WORKDIR /workspace
ENV PANDBOX_PROCESS_PROFILE=/opt/pandbox/runtime/process-profile.json \
    PANDBOX_SUPERVISOR=/opt/pandbox/runtime/bin/pandbox-supervisor
# Docker HostConfig.Init is the single PID 1 reaper. Clear the Node base
# entrypoint so direct runtime commands do not add a second wrapper.
ENTRYPOINT []
CMD ["/bin/bash"]

# The release manifest names the revision and version of this exact image.
ARG PANDBOX_SOURCE
ARG PREREQUISITE_DIGEST
LABEL io.pandbox.dependencies.base=$PREREQUISITE_DIGEST
LABEL io.pandbox.tool-unit.abi="debian-bookworm-v1"

LABEL io.pandbox.runtime.protocol="pandbox.runtime.v1" \
	io.pandbox.runtime.auth-owner-contract="478bbad3fddde8bd75faa9ee382858c6b6d58642801173aa4b67fba9764ef33c" \
      io.pandbox.runtime.contract="34184fd3cbdb21e4eab987bbb76cf3309f8c7e02c389e60f49c782066859f1b1" \
	org.opencontainers.image.source=$PANDBOX_SOURCE
