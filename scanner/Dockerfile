# SPDX-License-Identifier: AGPL-3.0-or-later
# SPDX-FileCopyrightText: 2026 The TierPlan Authors
#
# The scanner image: Trivy plus the tierplan-scanner wrapper, one container per
# scanning host (D-14). goreleaser does not build it: .github/workflows/scanner-release.yml
# does, with `docker buildx build` on the context `make scanner-context` lays out, which
# puts the wrapper for each platform at $TARGETPLATFORM/tierplan-scanner and the two
# Trivy release tarballs at build/scanner/ (scripts/scanner-source.sh fetches them and
# checks the signed checksums file against the pinned identity). `make scanner-image`
# builds the same context for one architecture and loads it locally.
#
# Trivy is Apache-2.0 and is not compiled here: the release tarball for the target
# architecture is unpacked in a stage that runs on the BUILD platform, so a build for
# arm64 needs no emulation (SCAN-07). The tarball's sha256 is checked here as well as
# by the script, so the bytes that were reviewed are the bytes shipped. Only the
# trivy binary and its LICENSE cross into the final stage. That stage is the same
# distroless "static" digest as Dockerfile, agent/Dockerfile, ingress/Dockerfile and
# keepalived/Dockerfile (bumped together, scripts/ingress-pin-check.sh): it has no
# shell, no busybox and no package manager, and it has no RUN.
#
# The wrapper (tierplan-scanner) is PID 1 (`idle`) and the agent runs `scan` in it with
# exec. The container runs as 65532:65532 (distroless nonroot). /data is created here
# owned by 65532, so a new named volume mounted there inherits that owner and no chown
# helper is needed. The Java DB stub is baked in: it is an empty schema-1 database,
# enough for Trivy to start offline when a scan does not look at Java archives.
#
# The image carries its evidence: Trivy's licence text at /licenses/trivy/LICENSE and a
# notice at /usr/share/doc/tierplan-scanner/NOTICE.md naming the source, the hashes and the
# signing identity. The build context needs scanner/image/ (data/, java-db/ and doc/).
#
# The Alpine build base is the one keepalived/Dockerfile uses, pinned by its multi-arch
# index digest. Bump deliberately, never by tag.
#
# Both tarball hashes below equal the constants of scripts/scanner-source.sh;
# scanner/dockerfile_test.go keeps them so.
FROM --platform=$BUILDPLATFORM alpine:3.24@sha256:f59abe656b692d901e184be3445e084786602108599d2a51d229c0f5a48c71bf AS trivy

ARG TARGETARCH

COPY build/scanner/trivy_0.76.2_Linux-64bit.tar.gz build/scanner/trivy_0.76.2_Linux-ARM64.tar.gz /src/

RUN set -eu; \
    case "${TARGETARCH}" in \
      amd64) file=trivy_0.76.2_Linux-64bit.tar.gz; sum=bc0fc726e017b8927a62b2d3531d7a84ee01769daf5c99ed866dced54089fdbf ;; \
      arm64) file=trivy_0.76.2_Linux-ARM64.tar.gz; sum=ab9d51f86e6a5fb936f605faff6b593ac51bc378fff4d3e8b9d58358b9c367c3 ;; \
      *) echo "scanner image: unsupported architecture ${TARGETARCH}" >&2; exit 1 ;; \
    esac; \
    cd /src; \
    echo "${sum}  ${file}" | sha256sum -c -; \
    mkdir -p /out; \
    tar -xzf "${file}" -C /out trivy LICENSE

FROM gcr.io/distroless/static-debian13@sha256:58133991db06659feaabe0f4e97a35cebf15ef4ea08f8a4c6d2ee5f75e4aa6a0

ARG TARGETPLATFORM

LABEL org.opencontainers.image.title="TierPlan scanner" \
      org.opencontainers.image.description="Trivy 0.76.2 and the TierPlan wrapper: the sandboxed vulnerability scanner a TierPlan agent runs on its host" \
      org.opencontainers.image.source="https://github.com/ianglennon/tierplan" \
      org.opencontainers.image.url="https://github.com/ianglennon/tierplan" \
      org.opencontainers.image.licenses="AGPL-3.0-or-later AND Apache-2.0" \
      org.opencontainers.image.vendor="The TierPlan Authors" \
      tierplan.role="scanner" \
      tierplan.keep="true" \
      tierplan.trivy.version="0.76.2" \
      tierplan.trivy.sha256.amd64="bc0fc726e017b8927a62b2d3531d7a84ee01769daf5c99ed866dced54089fdbf" \
      tierplan.trivy.sha256.arm64="ab9d51f86e6a5fb936f605faff6b593ac51bc378fff4d3e8b9d58358b9c367c3"

COPY --from=trivy /out/trivy /usr/local/bin/trivy
COPY --from=trivy /out/LICENSE /licenses/trivy/LICENSE
COPY scanner/image/doc/NOTICE.md /usr/share/doc/tierplan-scanner/NOTICE.md
COPY $TARGETPLATFORM/tierplan-scanner /usr/local/bin/tierplan-scanner
COPY scanner/image/java-db/ /usr/local/share/tierplan-scanner/java-db/
COPY --chown=65532:65532 scanner/image/data/ /data/

USER 65532:65532

STOPSIGNAL SIGTERM

ENTRYPOINT ["/usr/local/bin/tierplan-scanner", "idle"]
