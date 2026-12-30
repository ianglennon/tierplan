# SPDX-License-Identifier: Apache-2.0
# SPDX-FileCopyrightText: 2026 The TierPlan Authors
#
# The runtime image. goreleaser (dockers_v2) builds it: it puts the binary for
# each platform at $TARGETPLATFORM/tierplan in the build context. To build it by
# hand, put linux/amd64/tierplan or linux/arm64/tierplan next to this file.
#
# The build context must also hold build/sbom/tierplan-web.spdx.json (`make web-sbom`
# writes it; goreleaser copies it in through extra_files). The image carries it at
# /usr/share/tierplan/sbom/web.spdx.json, so BuildKit's SBOM scanner lists the web
# interface's npm packages in the image attestation (D-25). A hand build lays it out
# next to linux/<arch>/tierplan. The context also needs LICENSE and NOTICE at its root
# (goreleaser copies them in through extra_files); the image carries them at
# /licenses/tierplan/.
#
# The base is distroless "static" (no shell, no package manager, no libc), the
# root-capable variant and not :nonroot. TierPlan starts as root only to fix the
# ownership of /data and to join the Docker socket's group, then drops itself to
# UID and GID 1000 (D-17, internal/privdrop). That is why there is no USER line:
# `docker exec <container> tierplan ...` must reach the same drop (RESEARCH A8).
# The digest below is the multi-arch index of gcr.io/distroless/static-debian13 as resolved on
# 2026-10-02; bump it deliberately, never by tag.
FROM gcr.io/distroless/static-debian13@sha256:58133991db06659feaabe0f4e97a35cebf15ef4ea08f8a4c6d2ee5f75e4aa6a0

ARG TARGETPLATFORM

LABEL org.opencontainers.image.title="TierPlan" \
      org.opencontainers.image.description="A web-based manager for Docker Swarm clusters and standalone Docker hosts" \
      org.opencontainers.image.source="https://github.com/ianglennon/tierplan" \
      org.opencontainers.image.url="https://github.com/ianglennon/tierplan" \
      org.opencontainers.image.licenses="Apache-2.0" \
      org.opencontainers.image.vendor="The TierPlan Authors"

COPY $TARGETPLATFORM/tierplan /usr/local/bin/tierplan
COPY build/sbom/tierplan-web.spdx.json /usr/share/tierplan/sbom/web.spdx.json
COPY LICENSE NOTICE /licenses/tierplan/

ENV TIERPLAN_DATA_DIR=/data
# /data is created root-owned when the volume is new; privdrop hands it to 1000
# before the server touches it, which covers named volumes and bind mounts alike.
VOLUME ["/data"]
EXPOSE 7480

# A distroless image has no curl, so the binary probes itself. It always probes
# https and verifies TierPlan's own certificate (D-03, D-86).
#
# The engine probes every second (--start-interval) until the first success, so
# after a restart the swarm VIP admits the new task about a second after TierPlan
# answers, rather than at the engine's default 5 s start probe. Measured on
# Engine 29 in Phase 36 (D-14): the window was 5.0 s, now about 1.0 s. Engine 24
# ignores the flag and first probes at the 30 s interval, so there the window can
# last until then.
#
# No failed probe counts for the first 35 minutes (--start-period), which is above
# the longest time an update gives a new version to migrate the database
# (helper.ReadyLimit, at most 30 minutes), so swarm does not replace a server that
# is still migrating (D-45). A container that was healthy once is judged by the
# 30 s interval as before: 3 failures. The price is that swarm replaces a server
# that hangs before its first success only after 35 minutes.
HEALTHCHECK --interval=30s --timeout=5s --start-period=35m --start-interval=1s --retries=3 \
  CMD ["/usr/local/bin/tierplan", "healthcheck"]

ENTRYPOINT ["/usr/local/bin/tierplan"]
CMD ["serve"]
