#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# SPDX-FileCopyrightText: 2026 The TierPlan Authors
#
# The one definition of the swarm shards (Phase 47, D-02, D-04). The swarm-tagged
# suite (internal/agents) is too long for one leg, so make test-swarm can run it as
# shards, one `go test` per shard, each selecting top-level tests by name. A shard
# is a name and a pattern:
#   - the explicit shards are the table below, and are listed here and nowhere else;
#   - `rest` is the complement of every explicit shard (`-skip` of their patterns
#     joined with a vertical bar), so a test added later always lands in a shard by
#     construction.
# Patterns must be plain anchored test names or alternations, such as ^TestA$ or
# ^Test(A|B)$: the guard matches them with grep -E, and the flag reaches go test
# inside single quotes in the Makefile, so a pattern may not contain a single quote
# or whitespace.
#
# Usage:
#   scripts/swarm-shards.sh names                          every shard name, rest last
#   scripts/swarm-shards.sh flags SHARD                    the go test flag that selects SHARD
#   scripts/swarm-shards.sh check [--list-file FILE] [--defs FILE]
#                                                          the guard that make lint runs
# check lists the swarm-tagged top-level tests (or reads them from FILE, one per line)
# and fails when a shard selects no test, a test is in two shards, TestSwarmShared is
# not in the shard named shared (D-03: its subtests share one swarm), or rest is empty.
# --defs reads the explicit shards from FILE (name TAB pattern per line) instead of the
# table; it is for the script's own fixtures, and flags always uses the table.
# Exit codes: 0 ok, 1 the guard found a problem, 2 usage or an unknown shard.
set -euo pipefail

cd "$(cd "$(dirname "$0")/.." && pwd)"

# name TAB pattern, one explicit shard per line.
table() {
  printf '%s\t%s\n' 'shared' '^TestSwarmShared$'
}

usage() {
  {
    echo "usage: scripts/swarm-shards.sh names"
    echo "       scripts/swarm-shards.sh flags SHARD"
    echo "       scripts/swarm-shards.sh check [--list-file FILE] [--defs FILE]"
  } >&2
  exit 2
}

# Shard definitions are read into two parallel arrays by load_defs FILE-or-empty.
shard_names=()
shard_patterns=()
load_defs() {
  local file="${1:-}" line name pattern
  shard_names=()
  shard_patterns=()
  while IFS= read -r line || [ -n "${line}" ]; do
    case "${line}" in '' | '#'*) continue ;; esac
    name="${line%%$'\t'*}"
    pattern="${line#*$'\t'}"
    shard_names+=("${name}")
    shard_patterns+=("${pattern}")
  done < <(if [ -n "${file}" ]; then cat -- "${file}"; else table; fi)
}

# A pattern the recipe cannot carry inside single quotes. Prints the problem line.
pattern_problem() {
  local name="$1" pattern="$2"
  case "${pattern}" in
    '' | *"'"* | *[[:space:]]*)
      echo "swarm-shards: the pattern of shard ${name} contains a quote or a space (or is empty)"
      return 1
      ;;
  esac
  return 0
}

cmd_names() {
  load_defs ""
  local n
  for n in "${shard_names[@]}"; do printf '%s\n' "${n}"; done
  printf 'rest\n'
}

cmd_flags() {
  local want="${1:-}" i joined=""
  load_defs ""
  if [ "${want}" = "rest" ]; then
    for i in "${!shard_names[@]}"; do
      if ! msg="$(pattern_problem "${shard_names[$i]}" "${shard_patterns[$i]}")"; then
        echo "${msg}" >&2
        exit 2
      fi
      joined="${joined:+${joined}|}${shard_patterns[$i]}"
    done
    printf -- '-skip=%s\n' "${joined}"
    return 0
  fi
  for i in "${!shard_names[@]}"; do
    if [ "${shard_names[$i]}" = "${want}" ]; then
      if ! msg="$(pattern_problem "${want}" "${shard_patterns[$i]}")"; then
        echo "${msg}" >&2
        exit 2
      fi
      printf -- '-run=%s\n' "${shard_patterns[$i]}"
      return 0
    fi
  done
  echo "swarm-shards: unknown shard '${want}'; the shards are: $(cmd_names | tr '\n' ' ')" >&2
  exit 2
}

cmd_check() {
  local list_file="" defs_file="" listing pkgs tests i j problems=0
  while [ "$#" -gt 0 ]; do
    case "$1" in
      --list-file) [ "$#" -ge 2 ] || usage; list_file="$2"; shift 2 ;;
      --defs) [ "$#" -ge 2 ] || usage; defs_file="$2"; shift 2 ;;
      *) usage ;;
    esac
  done
  for f in "${list_file}" "${defs_file}"; do
    if [ -n "${f}" ] && [ ! -f "${f}" ]; then
      echo "swarm-shards: ${f} does not exist" >&2
      exit 2
    fi
  done

  if [ -n "${list_file}" ]; then
    listing="$(cat -- "${list_file}")"
  else
    # Captured first: a failing tagged-packages.sh or go test must fail the check, not
    # read as an empty list. go test -list ignores -run and -skip, so membership is
    # computed below and never asked of go test.
    if ! pkgs="$(scripts/tagged-packages.sh swarm)"; then
      echo "swarm-shards: scripts/tagged-packages.sh swarm failed" >&2
      exit 1
    fi
    # shellcheck disable=SC2086 # one import path per line, no spaces in them
    if ! listing="$(go test -tags=swarm -list '.*' ${pkgs})"; then
      echo "swarm-shards: go test -tags=swarm -list failed" >&2
      exit 1
    fi
  fi
  tests="$(printf '%s\n' "${listing}" | { grep -E '^(Test|Fuzz|Benchmark|Example)' || true; } | sort -u)"

  load_defs "${defs_file}"
  for i in "${!shard_names[@]}"; do
    if ! msg="$(pattern_problem "${shard_names[$i]}" "${shard_patterns[$i]}")"; then
      echo "${msg}"
      problems=$((problems + 1))
    fi
  done
  if [ "${problems}" -gt 0 ]; then exit 1; fi

  if [ -z "${tests}" ]; then
    echo "swarm-shards: the tagged package lists no test"
    exit 1
  fi

  # members[i] is the newline-separated list of tests shard i selects.
  declare -a members
  local t count_rest rest_tests="" summary="" n
  for i in "${!shard_names[@]}"; do
    members[i]="$(printf '%s\n' "${tests}" | { grep -E -- "${shard_patterns[$i]}" || true; })"
    if [ -z "${members[$i]}" ]; then
      echo "swarm-shards: shard ${shard_names[$i]} selects no test (pattern ${shard_patterns[$i]}); a renamed test would run nothing and pass"
      problems=$((problems + 1))
    fi
  done

  while IFS= read -r t; do
    local owners=()
    for i in "${!shard_names[@]}"; do
      if printf '%s\n' "${members[$i]}" | grep -qxF -- "${t}"; then owners+=("${shard_names[$i]}"); fi
    done
    case "${#owners[@]}" in
      0) rest_tests="${rest_tests}${t}"$'\n' ;;
      1) ;;
      *)
        echo "swarm-shards: ${t} is selected by two shards: ${owners[*]}"
        problems=$((problems + 1))
        ;;
    esac
  done <<<"${tests}"

  local shared_found=0
  for i in "${!shard_names[@]}"; do
    if [ "${shard_names[$i]}" = "shared" ] && printf '%s\n' "${members[$i]}" | grep -qxF 'TestSwarmShared'; then
      shared_found=1
    fi
  done
  if [ "${shared_found}" -ne 1 ]; then
    echo "swarm-shards: TestSwarmShared is not in the shard named shared (D-03: its subtests share one swarm)"
    problems=$((problems + 1))
  fi

  count_rest=0
  if [ -n "${rest_tests}" ]; then count_rest="$(printf '%s' "${rest_tests}" | grep -c '^')"; fi
  if [ "${count_rest}" -eq 0 ]; then
    echo "swarm-shards: rest is empty; every test is in an explicit shard"
    problems=$((problems + 1))
  fi

  if [ "${problems}" -gt 0 ]; then exit 1; fi

  plural() { if [ "$1" -eq 1 ]; then echo "$1 test"; else echo "$1 tests"; fi; }
  for i in "${!shard_names[@]}"; do
    n="$(printf '%s\n' "${members[$i]}" | grep -c '^')"
    summary="${summary}${shard_names[$i]} $(plural "${n}"), "
  done
  echo "swarm-shards: ${summary}rest $(plural "${count_rest}")"
}

case "${1:-}" in
  names) [ "$#" -eq 1 ] || usage; cmd_names ;;
  flags) [ "$#" -eq 2 ] || usage; cmd_flags "$2" ;;
  check) shift; cmd_check "$@" ;;
  *) usage ;;
esac
