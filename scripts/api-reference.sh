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
#          The page also carries the same notices inside itself, in a closed details
#          element at the bottom (AM-10), so a copy of the page alone has them.
#
# Needs pnpm, Node and jq, nothing else. Steps: check the spec; install the pinned
# package from its frozen lockfile with install scripts off; render into a
# temporary directory inside the output directory with telemetry and update checks
# off; run scripts/api-reference-check.sh on that file; write the licence notices
# that travel with the page; check the page's own bundled code against them; embed them
# in the page and check that the embedded copy is the same text; move both into place.
# The move is a rename inside one directory, so an interrupted or parallel build leaves
# the old files or whole new ones, and a page that fails a check is never left. Two
# builds of the same input give the same bytes.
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

# The notices of the tool and of the code it puts inside the page (D-13, AM-05). The file
# lists notices and is not a legal opinion; whether it is enough is the maintainer's call
# (docs/release-checklist.md). Every part is read from a file, so a missing or empty one
# fails the build and the page never goes out without its notices.
tool_dir="${ROOT}/tools/api-reference/node_modules/@redocly/cli"
tool_version="$(jq -r '.devDependencies["@redocly/cli"] // empty' "${ROOT}/tools/api-reference/package.json")"
[ -n "${tool_version}" ] || fail "tools/api-reference/package.json does not pin @redocly/cli"
[ "$(jq -r .version "${tool_dir}/package.json")" = "${tool_version}" ] ||
  fail "the installed @redocly/cli is not ${tool_version}"
for part in "${tool_dir}/LICENSE" "${tool_dir}/THIRD_PARTY_NOTICES" \
  "${ROOT}/tools/api-reference/extra-notices.txt" "${ROOT}/LICENSE"; do
  [ -s "${part}" ] || fail "${part} is missing or empty"
done
{
  echo "Licence notices for tierplan-api-reference.html"
  echo "================================================"
  echo
  echo "tierplan-api-reference.html is built from TierPlan's openapi.json by @redocly/cli"
  echo "${tool_version}, and the page contains third-party code. This file lists the notices of"
  echo "that code: the licence of the tool itself, the tool's own list of third-party notices,"
  echo "the notices that list leaves out or gives under another version, and the Apache"
  echo "License 2.0 text. It is a list of notices and not a legal opinion."
  echo
  echo "Part 1. @redocly/cli ${tool_version}: LICENSE"
  echo "------------------------------------------------"
  cat "${tool_dir}/LICENSE"
  echo
  echo
  echo "Part 2. @redocly/cli ${tool_version}: THIRD_PARTY_NOTICES"
  echo "------------------------------------------------"
  cat "${tool_dir}/THIRD_PARTY_NOTICES"
  echo
  echo "Part 3. Further notices (tools/api-reference/extra-notices.txt)"
  echo "------------------------------------------------"
  cat "${ROOT}/tools/api-reference/extra-notices.txt"
  echo
  echo "Part 4. Apache License 2.0 (the LICENSE file of TierPlan)"
  echo "------------------------------------------------"
  cat "${ROOT}/LICENSE"
} >"${tmp}/${LICENCES_NAME}"

# A library inside the page with no notice here stops the build and is printed, so that a
# new one in a later tool version is seen by a person (T-45-16). This runs on the page
# BEFORE the notices are embedded: the notices quote the banners, so on a page that holds
# them every banner would find its own copy (the check refuses such a page).
node "${ROOT}/scripts/api-reference-notices-check.mjs" "${tmp}/${NAME}" "${tmp}/${LICENCES_NAME}"

# The notices go inside the page too (AM-10). Then the finished page must hold them exactly
# once and equal to the file, and must pass the static check again: that check cuts the
# section out and examines the rest, and fails if the section holds any markup.
node "${ROOT}/scripts/api-reference-notices-embed.mjs" embed "${tmp}/${NAME}" "${tmp}/${LICENCES_NAME}"
node "${ROOT}/scripts/api-reference-notices-embed.mjs" verify "${tmp}/${NAME}" "${tmp}/${LICENCES_NAME}"
"${ROOT}/scripts/api-reference-check.sh" "${tmp}/${NAME}"

mv -f "${tmp}/${LICENCES_NAME}" "${OUT}/${LICENCES_NAME}"
mv -f "${tmp}/${NAME}" "${OUT}/${NAME}"

if command -v sha256sum >/dev/null; then
  sum="$(sha256sum "${OUT}/${NAME}" | cut -d' ' -f1)"
else
  sum="$(shasum -a 256 "${OUT}/${NAME}" | cut -d' ' -f1)"
fi
echo "api-reference: ${OUT}/${NAME} $(wc -c <"${OUT}/${NAME}") bytes sha256 ${sum}"
