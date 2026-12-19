#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# SPDX-FileCopyrightText: 2026 The TierPlan Authors
#
# Proves that a goreleaser snapshot carries the API reference (plan 45-06, DOC-07,
# D-10, D-11, D-13, AM-04): the page and its licence notices must each be
#   - a non-empty file in REFERENCE_DIR (build/api),
#   - listed exactly once in DIST_DIR/checksums.txt, with the sha256 of that file,
#   - named exactly once under checksum.extra_files and once under release.extra_files
#     in DIST_DIR/config.yaml, the configuration goreleaser really used.
#
# The last point is what a snapshot cannot show by its output: it skips the release
# step, so release.extra_files leaves no trace in dist/. The blocks are read by their
# top-level key, so a name that is only in the other block, or in an image's own
# extra_files, does not count.
#
# Usage: scripts/release-reference-check.sh DIST_DIR REFERENCE_DIR
# One "release-reference-check:" line per problem, exit 1 if there is any.
set -euo pipefail

if [ "$#" -ne 2 ]; then
  echo "usage: $0 DIST_DIR REFERENCE_DIR" >&2
  exit 2
fi
DIST="$1"
REF="$2"

NAMES=(tierplan-api-reference.html tierplan-api-reference-licences.txt)

problems=0
problem() {
  echo "release-reference-check: $1" >&2
  problems=$((problems + 1))
}

sha256_of() {
  if command -v sha256sum >/dev/null; then
    sha256sum "$1" | cut -d' ' -f1
  else
    shasum -a 256 "$1" | cut -d' ' -f1
  fi
}

# count_in_block KEY NAME: how many entries of the top-level block KEY's extra_files
# list name the file NAME (by the last path segment). A list item is "- glob: PATH" or
# "- PATH"; comments and other keys are ignored.
count_in_block() {
  awk -v blk="$1" -v name="$2" '
    /^[^[:space:]#]/ { inblk = ($0 ~ ("^" blk ":")); inx = 0; next }
    inblk && /^  [A-Za-z_]+:/ { inx = ($0 ~ /^  extra_files:/); next }
    inblk && inx && /^[[:space:]]+-[[:space:]]/ {
      v = $0
      sub(/^[[:space:]]+-[[:space:]]+/, "", v)
      sub(/^glob:[[:space:]]*/, "", v)
      gsub(/["\047]/, "", v)
      n = split(v, p, "/")
      if (p[n] == name) c++
    }
    END { print c + 0 }
  ' "${DIST}/config.yaml"
}

[ -f "${DIST}/checksums.txt" ] || problem "${DIST}/checksums.txt does not exist; was the snapshot run?"
[ -f "${DIST}/config.yaml" ] || problem "${DIST}/config.yaml does not exist; was the snapshot run?"
if [ "${problems}" -ne 0 ]; then
  exit 1
fi

for name in "${NAMES[@]}"; do
  file="${REF}/${name}"
  if [ ! -f "${file}" ]; then
    problem "${file} does not exist"
    want=""
  elif [ ! -s "${file}" ]; then
    problem "${file} is empty"
    want=""
  else
    want="$(sha256_of "${file}")"
  fi

  lines="$(awk -v name="${name}" '$2 == name || $2 == ("*" name)' "${DIST}/checksums.txt")"
  count=0
  if [ -n "${lines}" ]; then
    count="$(printf '%s\n' "${lines}" | wc -l | tr -d ' ')"
  fi
  if [ "${count}" -eq 0 ]; then
    problem "${name} is not listed in ${DIST}/checksums.txt"
  elif [ "${count}" -gt 1 ]; then
    problem "${name} is listed ${count} times in ${DIST}/checksums.txt"
  elif [ -n "${want}" ]; then
    have="$(printf '%s\n' "${lines}" | cut -d' ' -f1)"
    if [ "${have}" != "${want}" ]; then
      problem "${name} has sha256 ${have} in ${DIST}/checksums.txt but the file's is ${want}"
    fi
  fi

  for blk in checksum release; do
    n="$(count_in_block "${blk}" "${name}")"
    if [ "${n}" -eq 0 ]; then
      problem "${name} is not under ${blk}.extra_files in ${DIST}/config.yaml"
    elif [ "${n}" -gt 1 ]; then
      problem "${name} is under ${blk}.extra_files ${n} times in ${DIST}/config.yaml"
    fi
  done
done

if [ "${problems}" -ne 0 ]; then
  exit 1
fi
echo "release-reference-check: ${NAMES[0]} and ${NAMES[1]} are checksummed and attached"
