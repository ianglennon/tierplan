# SPDX-License-Identifier: Apache-2.0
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
# The image carries its evidence: Trivy's licence text at /licenses/trivy/LICENSE,
# TierPlan's own licence and notice at /licenses/tierplan/ (LICENSE and NOTICE), a
# notice at /usr/share/doc/tierplan-scanner/NOTICE.md naming the source, the hashes and the
# signing identity, and an SPDX entry at /usr/share/tierplan/sbom/tierplan-scanner.spdx.json
# that declares Trivy's and the wrapper's licences. The build context needs LICENSE and
# NOTICE at its root and scanner/image/ (data/, java-db/, doc/ and sbom/).
#
# The Alpine build base is the one keepalived/Dockerfile uses, pinned by its multi-arch
# index digest. Bump deliberately, never by tag.
#
# Both tarball hashes below equal the constants of scripts/scanner-source.sh;
# scanner/dockerfile_test.go keeps them so.
FROM --platform=$BUILDPLATFORM alpine:3.24@sha256:f59abe656b692d901e184be3445e084786602108599d2a51d229c0f5a48c71bf AS trivy

ARG TARGETARCH

# The SBOM entry for Trivy and the wrapper is a hand-written SPDX template with three
# placeholders: the tarball's file name and sha256, taken from the variables the verified
# RUN below already selected (so no second copy of a hash exists), and a created time from
# SOURCE_DATE_EPOCH (the epoch when unset) so a rebuild is identical. BuildKit's SBOM
# scanner finds Trivy by its Go build info and declares no licence for it; it merges this
# file, which does (D-05). The build fails if a placeholder is left.
ARG SOURCE_DATE_EPOCH=0
COPY build/scanner/trivy_0.76.2_Linux-64bit.tar.gz build/scanner/trivy_0.76.2_Linux-ARM64.tar.gz /src/
COPY scanner/image/sbom/tierplan-scanner.spdx.json.in /src/tierplan-scanner.spdx.json.in

RUN set -eu; \
    case "${TARGETARCH}" in \
      amd64) file=trivy_0.76.2_Linux-64bit.tar.gz; sum=bc0fc726e017b8927a62b2d3531d7a84ee01769daf5c99ed866dced54089fdbf ;; \
      arm64) file=trivy_0.76.2_Linux-ARM64.tar.gz; sum=ab9d51f86e6a5fb936f605faff6b593ac51bc378fff4d3e8b9d58358b9c367c3 ;; \
      *) echo "scanner image: unsupported architecture ${TARGETARCH}" >&2; exit 1 ;; \
    esac; \
    cd /src; \
    echo "${sum}  ${file}" | sha256sum -c -; \
    mkdir -p /out; \
    tar -xzf "${file}" -C /out trivy LICENSE; \
    mkdir -p /out/sbom; \
    created="$(date -u -d "@${SOURCE_DATE_EPOCH}" +%Y-%m-%dT%H:%M:%SZ)"; \
    sed -e "s/@TRIVY_FILE@/${file}/g" -e "s/@TRIVY_SHA256@/${sum}/g" -e "s/@CREATED@/${created}/g" \
      /src/tierplan-scanner.spdx.json.in >/out/sbom/tierplan-scanner.spdx.json; \
    ! grep -Eq '@[A-Z_0-9]+@' /out/sbom/tierplan-scanner.spdx.json

FROM gcr.io/distroless/static-debian13@sha256:58133991db06659feaabe0f4e97a35cebf15ef4ea08f8a4c6d2ee5f75e4aa6a0

ARG TARGETPLATFORM

LABEL org.opencontainers.image.title="TierPlan scanner" \
      org.opencontainers.image.description="Trivy 0.76.2 and the TierPlan wrapper: the sandboxed vulnerability scanner a TierPlan agent runs on its host" \
      org.opencontainers.image.source="https://github.com/ianglennon/tierplan" \
      org.opencontainers.image.url="https://github.com/ianglennon/tierplan" \
      org.opencontainers.image.licenses="Apache-2.0" \
      org.opencontainers.image.vendor="The TierPlan Authors" \
      tierplan.role="scanner" \
      tierplan.keep="true" \
      tierplan.trivy.version="0.76.2" \
      tierplan.trivy.sha256.amd64="bc0fc726e017b8927a62b2d3531d7a84ee01769daf5c99ed866dced54089fdbf" \
      tierplan.trivy.sha256.arm64="ab9d51f86e6a5fb936f605faff6b593ac51bc378fff4d3e8b9d58358b9c367c3"

COPY --from=trivy /out/trivy /usr/local/bin/trivy
COPY --from=trivy /out/LICENSE /licenses/trivy/LICENSE
COPY LICENSE NOTICE /licenses/tierplan/
COPY --from=trivy /out/sbom/tierplan-scanner.spdx.json /usr/share/tierplan/sbom/tierplan-scanner.spdx.json
COPY scanner/image/doc/NOTICE.md /usr/share/doc/tierplan-scanner/NOTICE.md
COPY $TARGETPLATFORM/tierplan-scanner /usr/local/bin/tierplan-scanner
COPY scanner/image/java-db/ /usr/local/share/tierplan-scanner/java-db/
COPY --chown=65532:65532 scanner/image/data/ /data/

USER 65532:65532

STOPSIGNAL SIGTERM

ENTRYPOINT ["/usr/local/bin/tierplan-scanner", "idle"]
