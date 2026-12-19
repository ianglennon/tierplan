#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# SPDX-FileCopyrightText: 2026 The TierPlan Authors
#
# Builds the API reference (plan 45-03, DOC-07, D-07 to D-09, AM-03, AM-06): one
# self-contained HTML file, always named tierplan-api-reference.html, made from the
# committed openapi.json by the pinned @redocly/cli in tools/api-reference/. That
# package is outside web/ and go.mod on purpose: it is a build tool that never
# ships in TierPlan, so it is not part of the product's licence gate or SBOM.
#
# Reads:   API_REFERENCE_SPEC     the OpenAPI document (default openapi.json)
# Takes:   API_REFERENCE_VERSION  the version in the page title (default dev)
#          API_REFERENCE_OUT      the output directory (default build/api)
# Writes:  ${API_REFERENCE_OUT}/tierplan-api-reference.html
#          ${API_REFERENCE_OUT}/tierplan-api-reference-licences.txt  (plan 45-06, D-13)
#
# Needs pnpm, Node and jq, nothing else. Steps: check the spec; install the pinned
# package from its frozen lockfile with install scripts off; render into a
# temporary directory inside the output directory with telemetry and update checks
# off; run scripts/api-reference-check.sh on that file; write the licence notices
# that travel with the page; move both into place. The move is a rename inside one
# directory, so an interrupted or parallel build leaves the old files or whole new
# ones, and a page that fails its check is never left.
#
#   make api-reference API_REFERENCE_VERSION=v0.4.0
set -euo pipefail

cd "$(dirname "$0")/.."
ROOT="$(pwd)"

VERSION="${API_REFERENCE_VERSION:-dev}"
SPEC="${API_REFERENCE_SPEC:-openapi.json}"
OUT="${API_REFERENCE_OUT:-build/api}"
NAME="tierplan-api-reference.html"
LICENCES_NAME="tierplan-api-reference-licences.txt"

case "${SPEC}" in /*) ;; *) SPEC="${ROOT}/${SPEC}" ;; esac
case "${OUT}" in /*) ;; *) OUT="${ROOT}/${OUT}" ;; esac

fail() {
  echo "api-reference: $1" >&2
  exit 1
}

for tool in pnpm node jq; do
  command -v "${tool}" >/dev/null || fail "${tool} is required"
done

# The version goes into the page title and a command line: a plain token only.
case "${VERSION}" in
  '' | *[!A-Za-z0-9._+-]*) fail "API_REFERENCE_VERSION '${VERSION}' must be letters, digits and . _ + - only" ;;
esac

[ -r "${SPEC}" ] || fail "${SPEC}: cannot read the OpenAPI document"
jq -e '(.openapi | type == "string") and (.paths | type == "object") and (.paths | length > 0)' "${SPEC}" >/dev/null 2>&1 ||
  fail "${SPEC}: not a JSON OpenAPI document with at least one path"

pnpm -C tools/api-reference install --frozen-lockfile --ignore-scripts

mkdir -p "${OUT}"
tmp="$(mktemp -d "${OUT}/.build.XXXXXX")"
trap 'rm -rf "${tmp}"' EXIT
trap 'exit 143' INT TERM HUP

# Telemetry and update checks off for this command only. The page bakes the choice
# in at build time (disableTelemetry true), and the check below insists on it.
REDOCLY_TELEMETRY=off \
  REDOCLY_SUPPRESS_NOTIFICATIONS=true \
  REDOCLY_SUPPRESS_UPDATE_NOTICE=true \
  pnpm -C tools/api-reference exec redocly build-docs "${SPEC}" \
  --output "${tmp}/${NAME}" \
  --inlineBundle \
  --template "${ROOT}/tools/api-reference/csp.hbs" \
  --openapi.showExtensions=x-tierplan-token \
  --title "TierPlan API reference ${VERSION}"

[ -s "${tmp}/${NAME}" ] || fail "the render produced no output"

"${ROOT}/scripts/api-reference-check.sh" "${tmp}/${NAME}"

# The notices of the tool and of the code it puts inside the page (D-13). A missing or
# empty LICENSE fails the build, so the page never goes out without it.
tool_dir="${ROOT}/tools/api-reference/node_modules/@redocly/cli"
[ -s "${tool_dir}/LICENSE" ] || fail "${tool_dir}/LICENSE is missing or empty"
cat "${tool_dir}/LICENSE" >"${tmp}/${LICENCES_NAME}"
[ -s "${tmp}/${LICENCES_NAME}" ] || fail "the licence notices came out empty"

mv -f "${tmp}/${LICENCES_NAME}" "${OUT}/${LICENCES_NAME}"
mv -f "${tmp}/${NAME}" "${OUT}/${NAME}"

if command -v sha256sum >/dev/null; then
  sum="$(sha256sum "${OUT}/${NAME}" | cut -d' ' -f1)"
else
  sum="$(shasum -a 256 "${OUT}/${NAME}" | cut -d' ' -f1)"
fi
echo "api-reference: ${OUT}/${NAME} $(wc -c <"${OUT}/${NAME}") bytes sha256 ${sum}"
