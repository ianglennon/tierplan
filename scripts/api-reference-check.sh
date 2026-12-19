#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# SPDX-FileCopyrightText: 2026 The TierPlan Authors
#
# Static check of a built API reference page (plan 45-03, DOC-07, AM-03). Usable on
# any file:
#
#   scripts/api-reference-check.sh build/api/tierplan-api-reference.html
#
# It prints one line per problem and exits 1 when there is any. It checks that
#   1. the file exists and is not empty;
#   2. it has a Content-Security-Policy meta element whose policy starts from
#      default-src 'none' (the template csp.hbs carries it; a page built with the
#      CLI's own template does not);
#   3. its configuration says disableTelemetry true, and says false nowhere;
#   4. no script, link, img or iframe element names an http, https or
#      protocol-relative source;
#   5. every http or https host that appears anywhere in the file is listed in
#      tools/api-reference/allowed-hosts.txt (override: API_REFERENCE_ALLOWED_HOSTS).
# A finished page also carries its licence notices as escaped text in a closed details
# element (plan 45-06, AM-10). The notices quote project URLs as plain text, so checks 2
# to 5 are run on the page WITH THAT SECTION CUT OUT, and nothing else is let through:
# the cut (scripts/api-reference-notices-embed.mjs strip) fails unless the section is one
# begin marker, the fixed details and pre element, text with no tag in it, and one end
# marker. A page with no section (the page before the notices are embedded) is checked
# whole, as before.
# Check 5 matches strings in code and text, not loads. The policy and the browser
# check (e2e/api-reference/offline.mjs) are what prove that nothing is loaded;
# the list exists so that a new host in a later version is looked at before it
# ships.
set -euo pipefail

cd "$(dirname "$0")/.."

if [ "$#" -ne 1 ] || [ -z "$1" ]; then
  echo "usage: scripts/api-reference-check.sh <page.html>" >&2
  exit 2
fi
file="$1"
allowed="${API_REFERENCE_ALLOWED_HOSTS:-tools/api-reference/allowed-hosts.txt}"

problems=0
problem() {
  echo "api-reference-check: ${file}: $1" >&2
  problems=$((problems + 1))
}

if [ ! -f "${file}" ]; then
  echo "api-reference-check: ${file}: no such file" >&2
  exit 1
fi
if [ ! -s "${file}" ]; then
  echo "api-reference-check: ${file}: the file is empty" >&2
  exit 1
fi
if [ ! -f "${allowed}" ]; then
  echo "api-reference-check: ${allowed}: the allowed-host list is missing" >&2
  exit 1
fi

# The page to examine: the file itself, or the file without its notices section.
page="${file}"
if grep -qE 'tierplan-licence-notices:(begin|end)' "${file}"; then
  if ! command -v node >/dev/null; then
    echo "api-reference-check: ${file}: node is required to examine the licence notices section" >&2
    exit 1
  fi
  stripped="$(mktemp "${TMPDIR:-/tmp}/api-reference-check.XXXXXX")"
  trap 'rm -f "${stripped}" "${stripped}.err"' EXIT
  if ! node scripts/api-reference-notices-embed.mjs strip "${file}" "${stripped}" 2>"${stripped}.err"; then
    while IFS= read -r line; do
      problem "${line}"
    done <"${stripped}.err"
    echo "api-reference-check: ${file}: ${problems} problem(s)" >&2
    exit 1
  fi
  page="${stripped}"
fi

# 2. The policy is an element, not a word in a comment.
if ! grep -qE "<meta http-equiv=\"Content-Security-Policy\" content=\"default-src 'none'[;\"]" "${page}"; then
  problem "no Content-Security-Policy meta element starting from default-src 'none'"
fi

# 3. Telemetry is off in the configuration baked into the page.
if ! grep -qE 'disableTelemetry"[[:space:]]*:[[:space:]]*true' "${page}"; then
  problem 'the configuration does not say disableTelemetry true'
fi
if grep -qE 'disableTelemetry"?[[:space:]]*:[[:space:]]*(false|!1)' "${page}"; then
  problem 'the configuration says disableTelemetry false'
fi

# 4. No element that loads something names a remote source.
elements="$(grep -oE '<(script|link|img|iframe)[^>]*>' "${page}" || true)"
if [ -n "${elements}" ]; then
  remote="$(printf '%s\n' "${elements}" | grep -E "(src|href)[[:space:]]*=[[:space:]]*[\"'\`]?(https?:)?//" || true)"
  if [ -n "${remote}" ]; then
    while IFS= read -r line; do
      problem "an element loads from another host: ${line}"
    done <<<"${remote}"
  fi
fi

# 5. Every host that appears is one a person has looked at.
listed="$(sed -e 's/#.*$//' -e 's/[[:space:]]*$//' -e 's/^[[:space:]]*//' "${allowed}" | grep -v '^$' || true)"
hosts="$(grep -oE 'https?://[A-Za-z0-9._-]+' "${page}" | sed -E 's#^https?://##' | tr 'A-Z' 'a-z' | sort -u || true)"
while IFS= read -r host; do
  [ -n "${host}" ] || continue
  if ! printf '%s\n' "${listed}" | grep -qxF -- "${host}"; then
    problem "the host ${host} appears and is not in ${allowed}"
  fi
done <<<"${hosts}"

if [ "${problems}" -gt 0 ]; then
  echo "api-reference-check: ${file}: ${problems} problem(s)" >&2
  exit 1
fi
echo "api-reference-check: ${file}: ok"
