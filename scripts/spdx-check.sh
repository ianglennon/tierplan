#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# SPDX-FileCopyrightText: 2026 The TierPlan Authors
#
# SPDX header gate (D-68, D-09). Every tracked .go, .ts, .tsx and .sql file must
# carry both SPDX lines in its first 5 lines: the licence line must be the exact
# Apache-2.0 identifier (a whole line, optionally closed by a comment terminator,
# so a compound expression such as "Apache-2.0 OR MIT" is not accepted). The gate
# also refuses an AGPL licence identifier in the first 5 lines of ANY tracked file,
# whatever its type: TierPlan is Apache-2.0. Usage:
#   scripts/spdx-check.sh [--with-exemptions] [file ...]
# With no files it scans every tracked file and applies the exemptions.
# Files named explicitly are checked with no path exemptions, unless
# --with-exemptions comes first (the tests use it to exercise the exemption list).
# Exempt: generated files ("Code generated" and "DO NOT EDIT" in the first 5
# lines), the generated paths listed below (their generators do not write that
# marker, or write it after line 5), and the two deliberate fail-first fixtures
# (scripts/testdata/spdx/missing.go has no header, scripts/testdata/spdx/agpl.go
# has an AGPL header). Copied-in third-party code is NOT exempt: it carries the
# header plus a provenance line (see CONTRIBUTING.md).
set -euo pipefail

cd "$(dirname "$0")/.."

EXEMPT_PREFIXES=(
  "web/src/api/schema.d.ts"
  "web/src/routeTree.gen.ts"
  "internal/store/sqlc/"
  "scripts/testdata/spdx/missing.go"
  "scripts/testdata/spdx/agpl.go"
)

# The exact Apache line: start of line or whitespace, the identifier, then an
# optional comment closer and end of line.
LICENSE_RE='(^|[[:space:]])SPDX-License-Identifier:[[:space:]]*Apache-2\.0[[:space:]]*(\*/|-->)?[[:space:]]*$'
COPYRIGHT_LINE="SPDX-FileCopyrightText: 2026 The TierPlan Authors"
# An AGPL identifier. Case-sensitive. Written so this script's own text never matches.
# Anywhere on the identifier line, so a compound expression (Apache-2.0 AND
# AGPL-3.0-or-later) is refused too.
AGPL_RE='SPDX-License-Identifier:.*[^A-Za-z]AGPL-[0-9]'

is_exempt() {
  local f="$1" prefix
  [ "$use_exemptions" -eq 1 ] || return 1
  for prefix in "${EXEMPT_PREFIXES[@]}"; do
    case "$f" in
      "$prefix"*) return 0 ;;
    esac
  done
  return 1
}

use_exemptions=1
if [ "${1:-}" = "--with-exemptions" ]; then
  shift
  files=("$@")
  agpl_files=("$@")
elif [ "$#" -gt 0 ]; then
  files=("$@")
  agpl_files=("$@")
  use_exemptions=0
else
  mapfile -t files < <(git ls-files '*.go' '*.ts' '*.tsx' '*.sql')
  # Any tracked text file that mentions an AGPL identifier anywhere; the 5-line
  # window is applied below, so an identifier quoted further down is not a header.
  # git grep exits 1 for no match; anything above that is a git error, and an
  # empty list from a failed scan must not pass.
  agpl_rc=0
  agpl_out="$(git grep -l -I -E "$AGPL_RE")" || agpl_rc=$?
  if [ "$agpl_rc" -gt 1 ]; then
    echo "SPDX check: git grep failed (exit $agpl_rc)" >&2
    exit 2
  fi
  agpl_files=()
  [ -z "$agpl_out" ] || mapfile -t agpl_files <<<"$agpl_out"
fi

failed=0
for f in "${files[@]}"; do
  is_exempt "$f" && continue
  [ -f "$f" ] || continue

  head5="$(head -n 5 -- "$f")"
  case "$head5" in
    *"Code generated"*"DO NOT EDIT"*) continue ;;
  esac
  if grep -Eq -- "$LICENSE_RE" <<<"$head5" && [[ "$head5" == *"$COPYRIGHT_LINE"* ]]; then
    continue
  fi
  echo "SPDX missing: $f"
  failed=1
done

for f in "${agpl_files[@]}"; do
  is_exempt "$f" && continue
  [ -f "$f" ] || continue
  if head -n 5 -- "$f" | grep -Eq -- "$AGPL_RE"; then
    echo "SPDX AGPL header refused: $f (TierPlan is Apache-2.0)"
    failed=1
  fi
done

exit "$failed"
