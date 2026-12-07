#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-or-later
# SPDX-FileCopyrightText: 2026 The TierPlan Authors
#
# Keeps the scanner pin single and honest (D-15, D-15a, D-15b, T-30-61, T-30-62).
#
# The agent compiles in agent/internal/scan/pin/scanner.pin.json: the scanner
# image repository, the index digest, the config digest of each architecture, the
# Trivy version and the Trivy DB schema. The check proves:
#   1. the file is well formed: v 1, the scanner repository, and either no
#      digests at all (unpublished) or an index digest plus both architectures,
#      each sha256:<64 hex>;
#   2. an optional wrapperProto is 1 or 2 (absent reads as 1): the protocol of the
#      wrapper in the pinned image. Images built before Phase 32 have no rematch
#      subcommand, so their pin has no wrapperProto, and --emit writes 2 for
#      images built from this commit on (the agent advertises rematch only for a
#      pin that says 2);
#   3. its Trivy version equals VERSION in scripts/scanner-source.sh, the
#      TrivyVersion constant of proto/scantest/db.go and the tierplan.trivy.version
#      label of scanner/Dockerfile, and its DB schema equals TrivyDBSchemaVersion.
# make lint runs it, so the pin cannot drift from what the repository builds and
# tests.
#
# Usage:
#   scripts/scanner-pin-check.sh [--published] [--pin FILE]
#   scripts/scanner-pin-check.sh --emit INDEX AMD64 ARM64
#
# --published also fails on the unpublished pin; release.yml runs it before
# goreleaser so no v* release ships an agent that pins no scanner (D-15b).
# --pin FILE checks FILE instead of the committed pin (the cross-file checks stay).
# --emit validates the three digests and prints the pin JSON for them, with the
# current Trivy version and schema and "wrapperProto":2; scanner-release.yml writes it to the job
# summary for the pin PR. Messages go to standard error.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "${ROOT}"

PIN=agent/internal/scan/pin/scanner.pin.json
SOURCE=scripts/scanner-source.sh
FIXTURE=proto/scantest/db.go
DOCKERFILE=scanner/Dockerfile
REPOSITORY="ghcr.io/ianglennon/tierplan-scanner"
DIGEST_RE='^sha256:[0-9a-f]{64}$'
USAGE="usage: scanner-pin-check.sh [--published] [--pin FILE] | --emit INDEX AMD64 ARM64"

PUBLISHED=0
EMIT=0
EMIT_ARGS=()
while [ "$#" -gt 0 ]; do
  case "$1" in
    --published)
      PUBLISHED=1
      shift
      ;;
    --pin)
      if [ "$#" -lt 2 ] || [ -z "$2" ]; then
        echo "${USAGE}" >&2
        exit 2
      fi
      PIN="$2"
      shift 2
      ;;
    --emit)
      if [ "$#" -ne 4 ]; then
        echo "${USAGE}" >&2
        exit 2
      fi
      EMIT=1
      EMIT_ARGS=("$2" "$3" "$4")
      shift 4
      ;;
    *)
      echo "${USAGE}" >&2
      exit 2
      ;;
  esac
done

if ! command -v jq >/dev/null 2>&1; then
  echo "scanner-pin-check: jq is required" >&2
  exit 2
fi

bad=0
fail() {
  echo "scanner-pin-check: $1" >&2
  bad=1
}

# The versions the repository builds and tests. A missing source is itself a failure.
src_version="$(sed -nE 's/^VERSION=([0-9]+\.[0-9]+\.[0-9]+)[[:space:]]*$/\1/p' "${SOURCE}" 2>/dev/null | head -n 1 || true)"
fix_version="$(sed -nE 's/^[[:space:]]*TrivyVersion[[:space:]]*=[[:space:]]*"([^"]+)".*$/\1/p' "${FIXTURE}" 2>/dev/null | head -n 1 || true)"
fix_schema="$(sed -nE 's/^[[:space:]]*TrivyDBSchemaVersion[[:space:]]*=[[:space:]]*([0-9]+).*$/\1/p' "${FIXTURE}" 2>/dev/null | head -n 1 || true)"
label_version="$(sed -nE 's/^[[:space:]]*tierplan\.trivy\.version="([^"]+)".*$/\1/p' "${DOCKERFILE}" 2>/dev/null | head -n 1 || true)"

[ -n "${src_version}" ] || fail "${SOURCE} holds no VERSION"
[ -n "${fix_version}" ] || fail "${FIXTURE} holds no TrivyVersion"
[ -n "${fix_schema}" ] || fail "${FIXTURE} holds no TrivyDBSchemaVersion"
[ -n "${label_version}" ] || fail "${DOCKERFILE} holds no tierplan.trivy.version label"
if [ -n "${src_version}" ] && [ -n "${fix_version}" ] && [ "${src_version}" != "${fix_version}" ]; then
  fail "${SOURCE} builds Trivy ${src_version} but ${FIXTURE} tests ${fix_version}"
fi
if [ -n "${src_version}" ] && [ -n "${label_version}" ] && [ "${src_version}" != "${label_version}" ]; then
  fail "${SOURCE} builds Trivy ${src_version} but ${DOCKERFILE} labels ${label_version}"
fi

if [ "${EMIT}" -eq 1 ]; then
  for i in 0 1 2; do
    if ! [[ "${EMIT_ARGS[$i]}" =~ ${DIGEST_RE} ]]; then
      case "${i}" in 0) n=index ;; 1) n=amd64 ;; *) n=arm64 ;; esac
      fail "the ${n} digest '${EMIT_ARGS[$i]}' is not sha256:<64 hex>"
    fi
  done
  [ "${EMIT_ARGS[1]}" != "${EMIT_ARGS[2]}" ] || fail "the amd64 and arm64 config digests are the same"
  [ "${bad}" -eq 0 ] || exit 1
  jq -cn --arg repo "${REPOSITORY}" --arg index "${EMIT_ARGS[0]}" \
    --arg amd64 "${EMIT_ARGS[1]}" --arg arm64 "${EMIT_ARGS[2]}" \
    --arg trivy "${src_version}" --argjson schema "${fix_schema}" \
    '{v: 1, repository: $repo, indexDigest: $index, configDigests: {amd64: $amd64, arm64: $arm64}, trivyVersion: $trivy, dbSchema: $schema, wrapperProto: 2}'
  exit 0
fi

if [ ! -f "${PIN}" ] || ! jq -e . "${PIN}" >/dev/null 2>&1; then
  echo "scanner-pin-check: ${PIN} is missing or is not JSON" >&2
  exit 1
fi

field() { jq -r "$1" "${PIN}"; }

[ "$(field '.v // empty')" = "1" ] || fail "${PIN}: v must be 1"
[ "$(field '.repository // empty')" = "${REPOSITORY}" ] || fail "${PIN}: repository must be ${REPOSITORY}"

index="$(field '.indexDigest // empty')"
amd64="$(field '.configDigests.amd64? // empty')"
arm64="$(field '.configDigests.arm64? // empty')"
nconfig="$(jq -r '(.configDigests // {}) | length' "${PIN}")"
if [ -z "${index}" ]; then
  if [ "${nconfig}" != "0" ]; then
    fail "${PIN}: indexDigest is empty but configDigests is not; an unpublished pin holds no digests"
  fi
else
  [[ "${index}" =~ ${DIGEST_RE} ]] || fail "${PIN}: indexDigest '${index}' is not sha256:<64 hex>"
  [[ "${amd64}" =~ ${DIGEST_RE} ]] || fail "${PIN}: configDigests.amd64 '${amd64}' is not sha256:<64 hex>"
  [[ "${arm64}" =~ ${DIGEST_RE} ]] || fail "${PIN}: configDigests.arm64 '${arm64}' is not sha256:<64 hex>"
  [ "${nconfig}" = "2" ] || fail "${PIN}: configDigests must hold exactly amd64 and arm64"
fi

# The type is tested in jq: the agent decodes wrapperProto into an int, so a string
# ("2") or a boolean passes a text comparison but makes the agent reject the whole pin.
wrapper_proto="$(field '.wrapperProto | tojson')"
if [ "$(jq -r 'if has("wrapperProto") then (.wrapperProto | type == "number" and (. == 1 or . == 2)) else true end' "${PIN}")" != "true" ]; then
  fail "${PIN}: wrapperProto '${wrapper_proto}' must be the number 1 or 2 (absent reads as 1)"
fi

pin_version="$(field '.trivyVersion // empty')"
pin_schema="$(field '.dbSchema // empty')"
for pair in "${SOURCE}:${src_version}" "${FIXTURE}:${fix_version}" "${DOCKERFILE}:${label_version}"; do
  where="${pair%%:*}"
  have="${pair#*:}"
  if [ -n "${have}" ] && [ "${pin_version}" != "${have}" ]; then
    fail "${PIN} pins Trivy '${pin_version}' but ${where} has ${have}"
  fi
done
if [ -n "${fix_schema}" ] && [ "${pin_schema}" != "${fix_schema}" ]; then
  fail "${PIN} has dbSchema '${pin_schema}' but ${FIXTURE} has ${fix_schema}"
fi

if [ "${PUBLISHED}" -eq 1 ] && [ -z "${index}" ]; then
  fail "the scanner pin is unpublished; run the scanner release and land the pin PR before a v* release (docs/release-checklist.md)"
fi

[ "${bad}" -eq 0 ] || exit 1
