#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# SPDX-FileCopyrightText: 2026 The TierPlan Authors
#
# Prints, one import path per line, the packages under ./internal/... whose test
# files differ when the build tag TAG is on. `make test-int` and `make test-swarm`
# run only these, because every other package's tests are the unit suite that
# `make test` already ran; running them again under a tag cost about 200
# job-minutes per CI run (06.1 RESEARCH, CI audit finding 1). The list is derived,
# never written down, so a newly tagged package cannot be missed, and an empty
# list is an error so a typo in a tag cannot turn the target into a no-op.
#
# With --run it prints instead one go test -run pattern that names the tests of
# the files that only the tag adds. `make test-selfupdate` and `make test-go` use
# it: the other tests of those packages are the unit suite.
#
# Usage: scripts/tagged-packages.sh [--run] TAG
# Exit codes: 0 list printed, 1 no package has tests under the tag, 2 usage.
set -euo pipefail

want=packages
if [ "${1:-}" = --run ]; then
  want=tests
  shift
fi
if [ "$#" -ne 1 ] || [ -z "$1" ]; then
  echo "usage: scripts/tagged-packages.sh [--run] TAG" >&2
  exit 2
fi
TAG="$1"

cd "$(cd "$(dirname "$0")/.." && pwd)"

list() {
  go list "$@" -f '{{.ImportPath}} {{.TestGoFiles}} {{.XTestGoFiles}}' ./internal/... | sort
}

plain="$(list)"
tagged="$(list -tags="${TAG}")"

# A line only in the tagged listing is a package whose test file list changed.
changed="$(comm -13 <(printf '%s\n' "${plain}") <(printf '%s\n' "${tagged}") | awk '{print $1}')"

if [ -z "${changed}" ]; then
  echo "tagged-packages: no package has tests under the build tag ${TAG}" >&2
  exit 1
fi
if [ "${want}" = packages ]; then
  printf '%s\n' "${changed}"
  exit 0
fi

# Every test file of those packages, one path per line.
files() {
  # shellcheck disable=SC2086
  go list "$@" -f '{{$d := .Dir}}{{range .TestGoFiles}}{{$d}}/{{.}}{{"\n"}}{{end}}{{range .XTestGoFiles}}{{$d}}/{{.}}{{"\n"}}{{end}}' ${changed} | grep . | sort
}
only="$(comm -13 <(files) <(files -tags="${TAG}"))"
# shellcheck disable=SC2086
names="$(sed -n 's/^func \(Test[A-Za-z0-9_]*\)([a-z]* \*testing\.T).*/\1/p' ${only} | sort -u | paste -sd'|' -)"
if [ -z "${names}" ]; then
  echo "tagged-packages: the files of the build tag ${TAG} hold no test" >&2
  exit 1
fi
printf '^(%s)$\n' "${names}"
