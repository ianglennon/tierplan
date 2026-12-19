#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# SPDX-FileCopyrightText: 2026 The TierPlan Authors
#
# Licence gate (D-70). Checks the Go dependencies of the server binary, the agent
# and the ingress supervisor on both release architectures (the three images), the
# Traefik binary the ingress image ships (D-01), the Trivy binary the scanner image
# ships (D-14), then the production pnpm
# dependencies of the SPA, against the allowlist in scripts/licence-check.mjs and
# the reviewed exceptions in licence-exceptions.txt.
#
# The web SBOM is generated and compared with pnpm's licence list as an exact
# name@version set (D-27, scripts/web-sbom.sh). The licences job runs on every pull
# request, so that set check runs whenever web/package.json or the lockfile changes,
# and on every other change too.
#
# go-licenses reports only what the target package imports, so test-only
# dependencies are excluded. The project's own module is ignored because it is
# TierPlan itself, not a dependency.
set -euo pipefail

cd "$(dirname "$0")/.."
ROOT="$(pwd)"

GO_LICENSES="github.com/google/go-licenses/v2@v2.0.1"

# One Go for the whole gate. go-licenses must load packages with the same Go it was
# built with, or it fails to load any ("some errors occurred when loading"). A
# `toolchain` line in a scanned go.mod (Traefik v3.7.23 has toolchain go1.27.5) or a
# GOTOOLCHAIN in the environment would otherwise switch the build and the scans to
# different Go versions. TierPlan's own go.mod pins the release toolchain
# (scripts/go-toolchain-check.sh); GOTOOLCHAIN=local deliberately ignores that pin
# here. The `go` lines still bind: a module that needs a newer Go than this one fails
# loudly.
export GOTOOLCHAIN=local

# `go run` with GOARCH set would compile go-licenses itself for the target
# architecture and then fail to execute it ("exec format error" for arm64 on an
# amd64 host). Build the tool once for the host, then point it at each target
# through the environment. The tool is never added to go.mod.
TOOLS="$(mktemp -d)"
trap 'rm -rf "${TOOLS}"' EXIT
GOBIN="${TOOLS}" go install "${GO_LICENSES}"

for arch in amd64 arm64; do
  echo "licences: go linux/${arch}"
  CGO_ENABLED=0 GOOS=linux GOARCH="${arch}" \
    "${TOOLS}/go-licenses" report ./cmd/tierplan --ignore github.com/ianglennon/tierplan \
    | node scripts/licence-check.mjs --format go-csv
done

# The agent is a separate module with its own dependency graph (yamux,
# websocket), shipped as its own binary on both architectures. The shared proto
# module is standard library only and is covered through the agent.
for arch in amd64 arm64; do
  echo "licences: agent go linux/${arch}"
  (cd agent && CGO_ENABLED=0 GOOS=linux GOARCH="${arch}" \
    "${TOOLS}/go-licenses" report ./cmd/tierplan-agent --ignore github.com/ianglennon/tierplan \
    | node ../scripts/licence-check.mjs --format go-csv)
done

# The ingress supervisor is a third module and the third image. Its dependency
# graph is the standard library, coder/websocket and go.yaml.in/yaml/v3
# (scripts/ingress-deps-check.sh keeps it that way); the shared proto module is
# covered here too. The Traefik binary it ships is scanned next.
for arch in amd64 arm64; do
  echo "licences: ingress go linux/${arch}"
  (cd ingress && CGO_ENABLED=0 GOOS=linux GOARCH="${arch}" \
    "${TOOLS}/go-licenses" report ./cmd/tierplan-ingress --ignore github.com/ianglennon/tierplan \
    | node ../scripts/licence-check.mjs --format go-csv)
done

# The scanner wrapper is a fourth module and ships as the entrypoint of the scanner image.
# Today it is standard library plus the shared proto module (depguard keeps it that way),
# which leaves go-licenses nothing to report, and licence-check.mjs rightly refuses an
# empty report. So the report runs only when a third-party package has crept in; when none
# has, the script says so and moves on.
for arch in amd64 arm64; do
  echo "licences: scanner go linux/${arch}"
  # go list runs on its own, so a failure (a broken go.mod, a bad replace) stops the
  # script here instead of reading as "no third-party packages"; only grep's "no line
  # left" is allowed to pass.
  deps="$(cd scanner && CGO_ENABLED=0 GOOS=linux GOARCH="${arch}" \
    go list -deps -f '{{if not .Standard}}{{.ImportPath}}{{end}}' ./cmd/tierplan-scanner)"
  third_party="$(printf '%s\n' "${deps}" | grep -v -e '^github.com/ianglennon/tierplan' -e '^$' || true)"
  if [ -z "${third_party}" ]; then
    echo "licences: scanner has no third-party packages (standard library and TierPlan modules only)"
    continue
  fi
  (cd scanner && CGO_ENABLED=0 GOOS=linux GOARCH="${arch}" \
    "${TOOLS}/go-licenses" report ./cmd/tierplan-scanner --ignore github.com/ianglennon/tierplan \
    | node ../scripts/licence-check.mjs --format go-csv)
done

# Traefik, from the tag held by the pinned image reference. The pin is read, never
# copied here, from the Dockerfile that ships it; scripts/ingress-pin-check.sh
# has first checked that the test harness pins the same reference (D-08) and that
# the image's NOTICE.md names the same tag.
tag="$(scripts/ingress-pin-check.sh --print-tag)"
if [ -z "${tag}" ]; then
  echo "licences: cannot read the Traefik tag from scripts/ingress-pin-check.sh" >&2
  exit 1
fi
git clone -q --depth 1 --branch "${tag}" https://github.com/traefik/traefik "${TOOLS}/traefik"
echo "licences: traefik ${tag} commit $(git -C "${TOOLS}/traefik" rev-parse HEAD)"
# The notice and the licence text the image ships must describe this tag: the commit
# must be the one NOTICE.md records (a force-moved tag would scan something else than
# was reviewed) and LICENSE.md must be the tag's own (WR-B-02).
scripts/ingress-pin-check.sh --check-clone "${TOOLS}/traefik"
for arch in amd64 arm64; do
  echo "licences: traefik go linux/${arch}"
  (cd "${TOOLS}/traefik" && CGO_ENABLED=0 GOOS=linux GOARCH="${arch}" \
    "${TOOLS}/go-licenses" report ./cmd/traefik \
    | node "${ROOT}/scripts/licence-check.mjs" --format go-csv)
done

# Trivy, from the release that scripts/scanner-source.sh pins. The tag is read from the
# script's VERSION, never copied here. Trivy is shipped as the release binary, but go-licenses
# reads the module tree it was built from, which is what the licence of every compiled-in
# dependency is decided on. A refused licence is a decision for the maintainer: do not add
# an exception for it here.
trivy_version="$(sed -n 's/^VERSION=//p' scripts/scanner-source.sh | head -n 1)"
if [ -z "${trivy_version}" ]; then
  echo "licences: cannot read the Trivy version from scripts/scanner-source.sh" >&2
  exit 1
fi
git clone -q --depth 1 --branch "v${trivy_version}" https://github.com/aquasecurity/trivy "${TOOLS}/trivy"
echo "licences: trivy v${trivy_version} commit $(git -C "${TOOLS}/trivy" rev-parse HEAD)"
for arch in amd64 arm64; do
  echo "licences: trivy go linux/${arch}"
  (cd "${TOOLS}/trivy" && CGO_ENABLED=0 GOOS=linux GOARCH="${arch}" \
    "${TOOLS}/go-licenses" report ./cmd/trivy \
    | node "${ROOT}/scripts/licence-check.mjs" --format go-csv)
done

echo "licences: pnpm (production)"
pnpm -C web licenses list --json --prod | node scripts/licence-check.mjs --format pnpm-json

echo "licences: web SBOM against pnpm licenses (D-27)"
scripts/web-sbom.sh "${TOOLS}/web.spdx.json"

echo "licences: OK"
