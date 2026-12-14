#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# SPDX-FileCopyrightText: 2026 The TierPlan Authors
#
# make docs-check: the checks that read prose, and nothing else. It is the docs job's only step,
# which CI runs when the change set is prose only (scripts/ci-changes.sh says code=false); on a
# code change the test, web and lint jobs run these same checks. docs/testing.md "Changes that
# touch only documentation" has the rule.
#
#   1. The Go tests named TestDocs*, in the packages that hold one. For each Go module (the
#      directories passed as arguments; make passes $(GO_MODULES)) it lists the packages with
#      go list and keeps those whose directory has a *_test.go with a line starting
#      "func TestDocs", so a TestDocs test added to a new package is picked up with no edit
#      here. Only those packages are built, never the whole suite. No -race: the test job runs
#      them under -race on every code change. It fails when no module has one, because a docs
#      job that runs no Go test proves nothing.
#   2. scripts/quarantine-check.sh, which reads docs/testing.md.
#   3. The web tests named *.docs.test.ts(x), through Vitest's file filter. Vitest exits 1 when
#      the filter matches no file, so this step cannot pass empty either.
#
# scripts/docs-tests-check.sh (make lint) keeps every test that reads docs inside this naming.
#
# Usage: scripts/docs-check.sh MODULE_DIR...
# Prints one summary line per step. Exit 0 when every step passed, 1 when one failed, 2 when
# go list failed.
set -uo pipefail

cd "$(dirname "$0")/.."

if [ "$#" -eq 0 ]; then
  echo "usage: $0 MODULE_DIR..." >&2
  exit 2
fi

status=0
ran=0

for m in "$@"; do
  # Capture first: a failure inside a process substitution would not stop the script, and a
  # module that cannot be listed must fail the check, never pass it.
  if ! listing="$(go -C "${m}" list -f '{{.Dir}}|{{.ImportPath}}' ./...)"; then
    echo "docs-check: go list failed in ${m}" >&2
    exit 2
  fi
  pkgs=()
  while IFS='|' read -r dir pkg; do
    [ -n "${dir}" ] || continue
    if grep -qs '^func TestDocs' "${dir}"/*_test.go; then
      pkgs+=("${pkg}")
    fi
  done <<<"${listing}"
  if [ "${#pkgs[@]}" -eq 0 ]; then
    continue
  fi
  ran=$((ran + ${#pkgs[@]}))
  if go -C "${m}" test -count=1 -timeout 5m -run '^TestDocs' "${pkgs[@]}"; then
    echo "docs-check: go ${m}: ok (${pkgs[*]})"
  else
    echo "docs-check: go ${m}: FAILED (${pkgs[*]})" >&2
    status=1
  fi
done

if [ "${ran}" -eq 0 ]; then
  echo "docs-check: no package holds a TestDocs test; a docs check that runs no Go test proves nothing" >&2
  status=1
fi

if scripts/quarantine-check.sh; then
  echo "docs-check: quarantine-check: ok"
else
  echo "docs-check: quarantine-check: FAILED" >&2
  status=1
fi

if pnpm -C web exec vitest run .docs.test.; then
  echo "docs-check: web .docs.test.: ok"
else
  echo "docs-check: web .docs.test.: FAILED (or no file matched)" >&2
  status=1
fi

exit "${status}"
