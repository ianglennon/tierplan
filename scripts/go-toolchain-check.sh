#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# SPDX-FileCopyrightText: 2026 The TierPlan Authors
#
# Keeps the Go a release is built with single and deliberate.
#
# v0.3.0 shipped go1.27.4 and v0.3.1 shipped go1.27.1: every go.mod named only the
# minor (`go 1.27`), so actions/setup-go installed whatever 1.27.x the self-hosted
# runner had cached. A `toolchain go1.N.P` line names the exact patch, and setup-go
# installs that version. This gate checks three things:
#
# 1. go.mod holds a `toolchain` line naming a full release (go1.N.P, never a bare minor).
# 2. agent/go.mod, ingress/go.mod, scanner/go.mod and proto/go.mod pin the same one.
#    The module list mirrors GO_MODULES in the Makefile.
# 3. The go command in the directory, with whatever GOTOOLCHAIN the environment has, is
#    that release (go env GOVERSION). Under the default auto mode this is the toolchain
#    the go command switches to, which is what goreleaser and `go -C scanner build` use.
#    The match is equality: a newer Go would make a release just as irreproducible.
#
# Usage: scripts/go-toolchain-check.sh [directory]
# The directory defaults to the repository root and holds go.mod, agent/go.mod,
# ingress/go.mod, scanner/go.mod and proto/go.mod. Messages go to standard error;
# on success one line goes to standard output.
set -euo pipefail

ROOT="${1:-$(cd "$(dirname "$0")/.." && pwd)}"

# The toolchain line of a go.mod: the version after `toolchain`, or nothing.
pin_of() {
  sed -nE 's/^toolchain[[:space:]]+([^[:space:]]+)[[:space:]]*$/\1/p' "$1" 2>/dev/null | head -n 1 || true
}

bad=0
pin="$(pin_of "${ROOT}/go.mod")"
if [ -z "${pin}" ]; then
  echo "go-toolchain-check: go.mod has no toolchain line" >&2
  exit 1
fi
if ! printf '%s\n' "${pin}" | grep -Eq '^go[0-9]+\.[0-9]+\.[0-9]+$'; then
  echo "go-toolchain-check: go.mod pins ${pin}, which is not a full release (go1.N.P)" >&2
  exit 1
fi

for rel in agent ingress scanner proto; do
  other="$(pin_of "${ROOT}/${rel}/go.mod")"
  if [ -z "${other}" ]; then
    echo "go-toolchain-check: ${rel}/go.mod has no toolchain line" >&2
    bad=1
  elif [ "${other}" != "${pin}" ]; then
    echo "go-toolchain-check: ${rel}/go.mod pins ${other}, go.mod pins ${pin}" >&2
    bad=1
  fi
done

active="$(cd "${ROOT}" && go env GOVERSION)"
if [ "${active}" != "${pin}" ]; then
  echo "go-toolchain-check: the go command here is ${active}, go.mod pins ${pin}" >&2
  bad=1
fi

[ "${bad}" -eq 0 ] || exit 1
echo "go-toolchain-check: ${pin} in go.mod, agent, ingress, scanner and proto"
