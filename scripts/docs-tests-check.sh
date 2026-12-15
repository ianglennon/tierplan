#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# SPDX-FileCopyrightText: 2026 The TierPlan Authors
#
# Keeps the docs-only fast path honest (quick task 261214-vb2, docs/testing.md "Changes that
# touch only documentation"). On a change that touches only prose, CI runs make docs-check, which
# runs the Go tests named TestDocs*, the web tests named *.docs.test.ts(x) and the quarantine
# check, and nothing else. A test that reads docs under another name would break unseen on a prose
# edit, so it fails here, in make lint, which runs on every code change (and adding a test is
# always a code change).
#
# Go (*_test.go): a top-level Test function that reads a file under docs/ or README.md, directly
# or through a helper of the same directory, must be named TestDocs*. The checker is
# scripts/docs-tests-check.go (go/ast, standard library only); its header lists what it follows
# and what it cannot see (method helpers, paths held in variables, helpers in another package).
#
# Web (*.test.ts, *.test.tsx): a file that reads a file (readFileSync, readFile( or ?raw) and
# names docs/ or README.md must be named *.docs.test.ts or *.docs.test.tsx. This one is a text
# match, so a file that only names docs/ in a URL (no read) is fine.
#
# Both: a "// docs-tests: <reason>" comment exempts the test (Go: on the line above the func or at
# the end of its line; web: anywhere in the file). Use it when another job already runs the test
# on a prose change. The reason is required.
#
# Usage: scripts/docs-tests-check.sh [FILE...]
# With no files it reads every Go and web test file the repository tracks or has not yet ignored
# (a tracked file deleted from the working tree is skipped). A name that contains _test.go gets
# the Go rule, so the .txt fixtures work. One line per finding:
#   docs-tests-check: <file>:<line>: <Name> reads docs (...) but is not named TestDocs* (docs/testing.md "Changes that touch only documentation")
#   docs-tests-check: <file>: reads a file and names docs/ or README.md; name it *.docs.test.ts(x)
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
  done < <(git ls-files -z --cached --others --exclude-standard -- '*_test.go' 'web/*.test.ts' 'web/*.test.tsx')
fi

go_files=()
web_files=()
for f in "${files[@]}"; do
  case "${f}" in
    *_test.go*) go_files+=("${f}") ;;
    *.test.ts | *.test.tsx) web_files+=("${f}") ;;
    *)
      echo "docs-tests-check: ${f}: not a Go (_test.go) or web (.test.ts, .test.tsx) test file" >&2
      exit 2
      ;;
  esac
done

status=0

# Web: a text match, one finding per file.
marker_re='//[[:space:]]*docs-tests:[[:space:]]*[^[:space:]]'
for f in "${web_files[@]}"; do
  if [ ! -f "${f}" ]; then
    echo "docs-tests-check: ${f}: no such file" >&2
    status=1
    continue
  fi
  case "${f}" in
    *.docs.test.ts | *.docs.test.tsx) continue ;;
  esac
  if grep -Eq 'readFileSync|readFile\(|\?raw' "${f}" \
    && grep -Eq 'docs/|README\.md' "${f}" \
    && ! grep -Eq "${marker_re}" "${f}"; then
    echo "docs-tests-check: ${f}: reads a file and names docs/ or README.md; name it *.docs.test.ts(x)" >&2
    status=1
  fi
done

# Go: the "--" keeps go run from reading a *_test.go argument as another source file. go run
# exits 1 whatever the program's code was and adds "exit status N" to its output; that line is
# read for the checker's real code (0, 1 or 2) and dropped, so every output line is a finding or
# an error. A failure with no such line is go run itself failing (a build error): exit 2.
if [ "${#go_files[@]}" -gt 0 ]; then
  err="$(mktemp)"
  trap 'rm -f "${err}"' EXIT
  rc=0
  go run scripts/docs-tests-check.go -- "${go_files[@]}" 2>"${err}" || rc=$?
  if [ "${rc}" -ne 0 ]; then
    code="$(sed -n 's/^exit status \([0-9][0-9]*\)$/\1/p' "${err}" | tail -n 1)"
    rc="${code:-2}"
  fi
  grep -v '^exit status [0-9]*$' "${err}" >&2 || true
  if [ "${rc}" -ne 0 ] && [ "${status}" -eq 0 ]; then
    status="${rc}"
  elif [ "${rc}" -eq 2 ]; then
    status=2
  fi
fi

exit "${status}"
