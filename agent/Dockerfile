# SPDX-License-Identifier: Apache-2.0
# SPDX-FileCopyrightText: 2026 The TierPlan Authors
#
# The agent image. goreleaser (dockers_v2) builds it: it puts the binary for
# each platform at $TARGETPLATFORM/tierplan-agent in the build context and copies
# the extra file agent/image/state/ to the same relative path. To build it by
# hand, lay a context out the same way (`make agent-image` does). The context
# also needs LICENSE and NOTICE at its root; the image carries them at
# /licenses/tierplan/.
#
# The base is the same distroless "static" digest as the server image (no shell,
# no package manager, no libc), the root-capable variant and not :nonroot. The
# agent starts as root only to read a root-only Docker secret and to join the
# Docker socket's group, then drops itself to UID and GID 1000 and sets
# no-new-privileges (D-21, D-22, agent/internal/privdrop). That is why there is
# no USER line: the drop is the binary's job, and a swarm service cannot ask
# the engine for it, because `docker service create` has no --security-opt.
# The digest below is the multi-arch index of gcr.io/distroless/static-debian13 as resolved on
# 2026-10-02; bump it deliberately, never by tag, and together with the server image.
FROM gcr.io/distroless/static-debian13@sha256:58133991db06659feaabe0f4e97a35cebf15ef4ea08f8a4c6d2ee5f75e4aa6a0

ARG TARGETPLATFORM

LABEL org.opencontainers.image.title="TierPlan agent" \
      org.opencontainers.image.description="Connects one Docker host to a TierPlan server; it dials out, so the host needs no inbound port" \
      org.opencontainers.image.source="https://github.com/ianglennon/tierplan" \
      org.opencontainers.image.url="https://github.com/ianglennon/tierplan" \
      org.opencontainers.image.licenses="Apache-2.0" \
      org.opencontainers.image.vendor="The TierPlan Authors"

COPY $TARGETPLATFORM/tierplan-agent /usr/local/bin/tierplan-agent

# The state directory is created here, owned by 1000 and private, so that a new
# named volume mounted on it inherits that ownership and the agent needs no
# CAP_CHOWN (RESEARCH A1, A16). The extra file only makes the directory
# non-empty in the build context.
COPY --chown=1000:1000 --chmod=0700 agent/image/state/ /var/lib/tierplan-agent/
COPY LICENSE NOTICE /licenses/tierplan/
VOLUME ["/var/lib/tierplan-agent"]

# The health check succeeds once this version of the agent has connected to
# TierPlan from this host (D-41). Without it swarm takes an agent that runs and
# cannot connect for healthy and replaces every node before the server can act;
# with it swarm stops at the first node. A distroless image has no curl, so the
# binary checks itself, from its state volume. An agent whose version is on
# record stays healthy while TierPlan is away. No --start-interval: Engine 24
# does not know it.
HEALTHCHECK --interval=5s --timeout=5s --start-period=3m --retries=3 CMD ["/usr/local/bin/tierplan-agent","healthcheck"]

ENTRYPOINT ["/usr/local/bin/tierplan-agent"]
