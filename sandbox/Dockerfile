# Reference agent image for transport.DockerSandbox: pinned Claude Code CLI,
# git for clone mode, iproute2 (AppleSandbox's network lock-down runs `ip route`
# before dropping root), non-root uid 1000, nothing else.
#   docker build -t agents/agent:2.1.332 sandbox/
FROM node:22-bookworm-slim
ARG CLAUDE_CODE_VERSION=2.1.332
RUN apt-get update && apt-get install -y --no-install-recommends git ca-certificates iproute2 \
 && rm -rf /var/lib/apt/lists/* \
 && npm install -g @anthropic-ai/claude-code@${CLAUDE_CODE_VERSION} \
 && npm cache clean --force
# node:*-slim already has uid 1000 ("node"); HOME is a tmpfs at run time.
USER 1000:1000
ENV HOME=/home/agent DISABLE_AUTOUPDATER=1 CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1
ENTRYPOINT []
