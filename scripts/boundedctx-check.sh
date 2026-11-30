#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-or-later
# SPDX-FileCopyrightText: 2026 The TierPlan Authors
#
# Keeps docs/testing.md "Bounded contexts in slow tests" true: a test does not make one
# context with a deadline, spend it on slow setup (an image load, a swarm start, a service
# create, a pull, a push, an engine wait) and then use it again. The setup leaves it no budget
# and every later call fails at once. Call testsupport.Context(t) where the context is used,
# use testsupport.Steps(t) for many calls, or make the context after the setup.
#
# Go (*_test.go whose first //go:build line names integration or swarm). The checker is
# scripts/boundedctx-check.go (go/ast, standard library only): a variable assigned from
# testsupport.Context, context.WithTimeout, context.WithDeadline or a call of a Steps factory
# is a finding when a slow-setup call (the slowCalls and slowShell lists at the top of that
# file) ends after it is declared and the variable is used after that call ended, unless the
# declaration carries "// bounded-context: <reason>" on its line or the line above, with a
# reason. A context passed into the slow call itself is not reuse. A closure assigned to a
# local variable counts where it is called or passed.
#
# What it cannot see: a context stored in a struct field, a slow call it does not know by
# name, a package-local helper that wraps a listed call, and a shell command built by
# fmt.Sprintf or from a variable. docs/testing.md says how to add a helper to the lists.
#
# Usage: scripts/boundedctx-check.sh [FILE...]
# With no files it reads every *_test.go the repository tracks or has not yet ignored (a
# tracked file deleted from the working tree is skipped). A name that contains _test.go gets
# the rule, so the .txt fixtures work. One line per finding, sorted by file then line:
#   boundedctx-check: <file>:<line>: <var> is a bounded context made before <call> (line <n>) and used again at line <m> (docs/testing.md "Bounded contexts in slow tests")
# Exit 0 when clean, 1 on a finding or an explicit file that does not exist, 2 on a usage or
# parse error.
set -euo pipefail

cd "$(dirname "$0")/.."

files=()
if [ "$#" -gt 0 ]; then
  files=("$@")
else
  while IFS= read -r -d '' f; do
    if [ -f "${f}" ]; then
      files+=("${f}")
    fi
  done < <(git ls-files -z --cached --others --exclude-standard -- '*_test.go')
fi

if [ "${#files[@]}" -eq 0 ]; then
  exit 0
fi

# The "--" keeps go run from reading a *_test.go argument as another source file. go run
# exits 1 whatever the program's code was and adds "exit status N" to its output; that line
# is read for the checker's real code (0, 1 or 2) and dropped, so every output line is a
# finding or an error. A failure with no such line is go run itself failing (a build error):
# exit 2.
err="$(mktemp)"
trap 'rm -f "${err}"' EXIT
rc=0
go run scripts/boundedctx-check.go -- "${files[@]}" 2>"${err}" || rc=$?
if [ "${rc}" -ne 0 ]; then
  code="$(sed -n 's/^exit status \([0-9][0-9]*\)$/\1/p' "${err}" | tail -n 1)"
  rc="${code:-2}"
fi
grep -v '^exit status [0-9]*$' "${err}" >&2 || true
exit "${rc}"
