#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# SPDX-FileCopyrightText: 2026 The TierPlan Authors
#
# Proves that a binary is no test build (52-21, 52-28, D-56): the tag selfupdatetest builds in ways
# for TierPlan to fail on purpose (internal/selfupdate/faults) and to take releases from a file
# (internal/server/releases_tagged.go), which no published binary may hold. For each binary given it
# fails when
#   - no build information can be read from it, so that nothing is known of it,
#   - a -tags line of its build information names selfupdatetest, or
#   - it holds the name of the variable that stops the update helper, or
#   - it holds the path of the file of test releases.
# goreleaser runs it in a post hook on each binary it builds (.goreleaser.yaml: releases, the :edge
# images and make image), make scanner-context on the scanner's two, and make release-check once more on
# the three it built for this machine.
#
# Usage: scripts/release-tags-check.sh BINARY...
# One "release-tags-check:" line per problem, exit 1 if there is any, 2 on a usage error.
set -euo pipefail

TAG=selfupdatetest
VARIABLE=TIERPLAN_SELFUPDATE_TEST_STOP
RELEASES=/selfupdatetest/releases.json

if [ "$#" -eq 0 ]; then
  echo "usage: $0 BINARY..." >&2
  exit 2
fi

problems=0
problem() {
  echo "release-tags-check: $1" >&2
  problems=$((problems + 1))
}

for binary in "$@"; do
  if [ ! -f "${binary}" ]; then
    problem "${binary} is not there"
    continue
  fi
  # go version -m prints a "path" line for every Go binary that has its build information, and
  # for a file that is none it may still exit 0.
  info="$(go version -m "${binary}" 2>/dev/null || true)"
  if ! grep -q $'^\tpath\t' <<<"${info}"; then
    problem "${binary}: no build information can be read, so it cannot be told how it was built"
    continue
  fi
  if grep $'^\tbuild\t-tags=' <<<"${info}" | grep -q "${TAG}"; then
    problem "${binary} was built with the tag ${TAG}"
  fi
  if grep -qaF "${VARIABLE}" "${binary}"; then
    problem "${binary} holds ${VARIABLE}, the variable of a test build"
  fi
  if grep -qaF "${RELEASES}" "${binary}"; then
    problem "${binary} holds ${RELEASES}, the release file of a test build"
  fi
done

if [ "${problems}" -gt 0 ]; then
  exit 1
fi
echo "release-tags-check: no test build in $# binaries"
