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
#   scripts/swarm-shards.sh check [--list-file FILE] [--defs FILE] [--workflow FILE]
#                                                          the guard that make lint runs
# CI names the shards literally in the jobs that run make test-swarm (swarm and
# swarm-rest in .github/workflows/ci.yml), and check holds those jobs to this script.
# check lists the swarm-tagged top-level tests (or reads them from FILE, one per line)
# and fails when a shard selects no test, a test is in two shards, TestSwarmShared is
# not in the shard named shared (D-03: its subtests share one swarm), or rest is empty.
# --defs reads the explicit shards from FILE (name TAB pattern per line) instead of the
# table; it is for the script's own fixtures, and flags always uses the table.
# --workflow reads the CI jobs from FILE (default .github/workflows/ci.yml): every job
# that runs make test-swarm must pass SWARM_SHARD=${{ matrix.shard }}, the jobs' shards
# together must be the script's names exactly once each, every engine must have every
# shard once, no two legs of one job may sit on one physical host (runner_hosts below),
# and each later swarm job must list the one before it in needs, so no two swarm legs
# run at once on one host.
# Exit codes: 0 ok, 1 the guard found a problem, 2 usage or an unknown shard.
set -euo pipefail

cd "$(cd "$(dirname "$0")/.." && pwd)"

# name TAB pattern, one explicit shard per line.
table() {
  printf '%s\t%s\n' 'shared' '^TestSwarmShared$'
}

# runner VM label TAB physical host, one line per runner VM. This is the maintainer's
# runner topology: bp-a and bp-c run on one physical host, bp-b and bp-d on the other.
# Two swarm legs at once on one host contend for CPU and IO (each leg runs four dind
# nodes), so check fails a job whose legs share a host. Change this table when a runner
# moves; the guard then judges the CI jobs by the new pairing.
runner_hosts() {
  printf '%s\t%s\n' 'bp-a' 'host-ac' 'bp-c' 'host-ac' 'bp-b' 'host-bd' 'bp-d' 'host-bd'
}

usage() {
  {
    echo "usage: scripts/swarm-shards.sh names"
    echo "       scripts/swarm-shards.sh flags SHARD"
    echo "       scripts/swarm-shards.sh check [--list-file FILE] [--defs FILE] [--workflow FILE]"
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

# One record per line, TAB separated, from every job (a two-space key under jobs:) whose
# block has a non-comment line that runs make test-swarm:
#   JOB  name  needs (space separated)
#   LEG  job  engine  shard  vm   (an empty field is a missing key)
#   RUN  job  the line that runs make test-swarm
# Comment lines are skipped first: the comment above a job sits inside the block of the
# job before it, and it may name make test-swarm. needs is read only in the forms
# `needs: NAME` and `needs: [A, B]` on one line; any other form reads as no needs, so the
# check fails rather than passes.
workflow_records() {
  awk '
    function trim(s) { sub(/^[ \t]+/, "", s); sub(/[ \t]+$/, "", s); return s }
    function flush_leg() {
      if (in_entry) { legs[job] = legs[job] "LEG\t" job "\t" e_engine "\t" e_shard "\t" e_vm "\n" }
      in_entry = 0; e_engine = ""; e_shard = ""; e_vm = ""
    }
    function setkey(k, v) {
      v = trim(v)
      if (k == "engine") e_engine = v
      else if (k == "shard") e_shard = v
      else if (k == "vm") e_vm = v
    }
    function end_job() {
      if (job == "") return
      flush_leg()
      if (runs[job] != "") {
        order[++njobs] = job
      }
      in_include = 0
    }
    /^jobs:/ { in_jobs = 1; next }
    !in_jobs { next }
    /^[^ #]/ { end_job(); job = ""; in_jobs = 0; next }
    /^[ \t]*#/ { next }
    /^  [A-Za-z0-9_-]+:[ \t]*$/ {
      end_job()
      job = trim($0); sub(/:$/, "", job)
      next
    }
    job == "" { next }
    /^    needs:/ {
      v = $0; sub(/^    needs:[ \t]*/, "", v); sub(/[ \t]+#.*$/, "", v)
      gsub(/[\[\],]/, " ", v)
      needs[job] = trim(v)
      next
    }
    /^        include:[ \t]*$/ { in_include = 1; next }
    in_include && /^          - [A-Za-z_]+:/ {
      flush_leg(); in_entry = 1
      v = $0; sub(/^          - /, "", v)
      k = v; sub(/:.*$/, "", k)
      sub(/^[A-Za-z_]+:[ \t]*/, "", v)
      setkey(k, v)
      next
    }
    in_include && /^            [A-Za-z_]+:/ {
      v = $0; sub(/^            /, "", v)
      k = v; sub(/:.*$/, "", k)
      sub(/^[A-Za-z_]+:[ \t]*/, "", v)
      setkey(k, v)
      next
    }
    in_include { match($0, /^ */); if (RLENGTH < 10) { flush_leg(); in_include = 0 } }
    /make test-swarm/ { runs[job] = runs[job] trim($0) "\n" }
    END {
      end_job()
      for (i = 1; i <= njobs; i++) {
        j = order[i]
        print "JOB\t" j "\t" needs[j]
        n = split(runs[j], rl, "\n")
        for (r = 1; r <= n; r++) if (rl[r] != "") print "RUN\t" j "\t" rl[r]
        printf "%s", legs[j]
      }
    }
  ' "$1"
}

# check_workflow FILE: prints each problem on a line of its own and returns the count in
# workflow_problems; sets workflow_summary to "N CI legs in M jobs" when the shape is
# readable. Uses shard_names (the script's explicit names) plus rest.
workflow_problems=0
workflow_summary=""
check_workflow() {
  local file="$1" recs line kind a b c d e
  local -a jobs_order=() all_names=()
  local -A job_needs=() job_shards=() job_legcount=() host_of=()
  local -a leg_job=() leg_engine=() leg_shard=() leg_vm=()
  local nlegs=0 i j k n

  if [ ! -f "${file}" ]; then
    echo "swarm-shards: ${file} does not exist" >&2
    exit 2
  fi
  recs="$(workflow_records "${file}")"
  while IFS=$'\t' read -r kind a b; do
    [ -n "${kind}" ] || continue
    case "${kind}" in
      JOB) jobs_order+=("${a}"); job_needs["${a}"]="${b}"; job_legcount["${a}"]=0 ;;
      RUN)
        if [[ "${b}" != *'make test-swarm SWARM_SHARD=${{ matrix.shard }}'* ]]; then
          echo "swarm-shards: job ${a}: the run step does not pass the shard ('${b}'); it must be make test-swarm SWARM_SHARD=\${{ matrix.shard }}"
          workflow_problems=$((workflow_problems + 1))
        fi
        ;;
    esac
  done <<<"${recs}"
  while IFS=$'\t' read -r kind a b c d e; do
    [ "${kind}" = "LEG" ] || continue
    leg_job+=("${a}"); leg_engine+=("${b}"); leg_shard+=("${c}"); leg_vm+=("${d}")
    nlegs=$((nlegs + 1))
    job_legcount["${a}"]=$((job_legcount["${a}"] + 1))
  done <<<"${recs}"

  if [ "${#jobs_order[@]}" -eq 0 ]; then
    echo "swarm-shards: no swarm matrix was found in ${file}: no job runs make test-swarm"
    workflow_problems=$((workflow_problems + 1))
    return 0
  fi
  for j in "${jobs_order[@]}"; do
    if [ "${job_legcount[$j]}" -eq 0 ]; then
      echo "swarm-shards: no swarm matrix was found for job ${j}: it runs make test-swarm and has no include entry"
      workflow_problems=$((workflow_problems + 1))
    fi
  done

  # Rule 3: every leg names engine, shard and vm; one job names one shard.
  for i in "${!leg_job[@]}"; do
    for k in engine shard vm; do
      local -n ref="leg_${k}"
      if [ -z "${ref[$i]}" ]; then
        echo "swarm-shards: job ${leg_job[$i]} has an include entry with no ${k} (engine ${leg_engine[$i]:-?}, shard ${leg_shard[$i]:-?}, vm ${leg_vm[$i]:-?})"
        workflow_problems=$((workflow_problems + 1))
      fi
      unset -n ref
    done
    if [ -n "${leg_shard[$i]}" ]; then
      case " ${job_shards[${leg_job[$i]}]:-} " in
        *" ${leg_shard[$i]} "*) ;;
        *) job_shards["${leg_job[$i]}"]="${job_shards[${leg_job[$i]}]:-} ${leg_shard[$i]}" ;;
      esac
    fi
  done
  for j in "${jobs_order[@]}"; do
    n="$(printf '%s\n' ${job_shards[$j]:-} | grep -c . || true)"
    if [ "${n}" -gt 1 ]; then
      echo "swarm-shards: job ${j}'s legs name more than one shard (${job_shards[$j]# }); one job runs one shard, so the jobs can run in order"
      workflow_problems=$((workflow_problems + 1))
    fi
  done

  # Rule 4: the jobs' shards are the script's names exactly once each.
  all_names=("${shard_names[@]}" rest)
  for n in "${all_names[@]}"; do
    local runners=""
    for j in "${jobs_order[@]}"; do
      case " ${job_shards[$j]:-} " in *" ${n} "*) runners="${runners:+${runners} }${j}" ;; esac
    done
    case "$(printf '%s\n' ${runners} | grep -c . || true)" in
      0)
        echo "swarm-shards: shard ${n} is run by no CI job; its tests would stop running in CI"
        workflow_problems=$((workflow_problems + 1))
        ;;
      1) ;;
      *)
        echo "swarm-shards: shard ${n} is run by two CI jobs (${runners}); each shard runs once"
        workflow_problems=$((workflow_problems + 1))
        ;;
    esac
  done
  for j in "${jobs_order[@]}"; do
    for n in ${job_shards[$j]:-}; do
      case " ${all_names[*]} " in
        *" ${n} "*) ;;
        *)
          echo "swarm-shards: CI job ${j} names shard ${n}, which scripts/swarm-shards.sh does not define (it defines: ${all_names[*]})"
          workflow_problems=$((workflow_problems + 1))
          ;;
      esac
    done
  done

  # Rule 5: every engine has every shard once, across the jobs.
  local engines="" cnt
  for i in "${!leg_engine[@]}"; do
    case " ${engines} " in *" ${leg_engine[$i]} "*) ;; *) [ -z "${leg_engine[$i]}" ] || engines="${engines} ${leg_engine[$i]}" ;; esac
  done
  for e in ${engines}; do
    for n in "${all_names[@]}"; do
      cnt=0
      for i in "${!leg_engine[@]}"; do
        if [ "${leg_engine[$i]}" = "${e}" ] && [ "${leg_shard[$i]}" = "${n}" ]; then cnt=$((cnt + 1)); fi
      done
      if [ "${cnt}" -eq 0 ]; then
        echo "swarm-shards: engine ${e} has no CI leg for shard ${n}"
        workflow_problems=$((workflow_problems + 1))
      elif [ "${cnt}" -gt 1 ]; then
        echo "swarm-shards: engine ${e} has shard ${n} ${cnt} times"
        workflow_problems=$((workflow_problems + 1))
      fi
    done
  done

  # Rule 6: no two legs of one job on one physical host.
  while IFS=$'\t' read -r a b; do
    [ -n "${a}" ] && host_of["${a}"]="${b}"
  done < <(runner_hosts)
  for i in "${!leg_job[@]}"; do
    if [ -n "${leg_vm[$i]}" ] && [ -z "${host_of[${leg_vm[$i]}]:-}" ]; then
      echo "swarm-shards: job ${leg_job[$i]} puts a leg on VM ${leg_vm[$i]}, which the runner-host table in scripts/swarm-shards.sh lacks, so its host is unknown"
      workflow_problems=$((workflow_problems + 1))
    fi
    for j in "${!leg_job[@]}"; do
      [ "${j}" -gt "${i}" ] || continue
      [ "${leg_job[$j]}" = "${leg_job[$i]}" ] || continue
      [ -n "${leg_vm[$i]}" ] && [ -n "${leg_vm[$j]}" ] || continue
      if [ -n "${host_of[${leg_vm[$i]}]:-}" ] && [ "${host_of[${leg_vm[$i]}]:-}" = "${host_of[${leg_vm[$j]}]:-}" ]; then
        echo "swarm-shards: job ${leg_job[$i]} runs legs on ${leg_vm[$i]} and ${leg_vm[$j]} at once, and both are on ${host_of[${leg_vm[$i]}]}; two swarm legs on one physical host contend for CPU and IO"
        workflow_problems=$((workflow_problems + 1))
      fi
    done
  done

  # Rule 7: in file order, each swarm job after the first needs the one before it.
  for i in "${!jobs_order[@]}"; do
    [ "${i}" -gt 0 ] || continue
    case " ${job_needs[${jobs_order[$i]}]} " in
      *" ${jobs_order[$((i - 1))]} "*) ;;
      *)
        echo "swarm-shards: job ${jobs_order[$i]} does not list ${jobs_order[$((i - 1))]} in its needs, so their legs could run at once on one host"
        workflow_problems=$((workflow_problems + 1))
        ;;
    esac
  done

  workflow_summary="${nlegs} CI legs in ${#jobs_order[@]} jobs"
}

cmd_check() {
  local list_file="" defs_file="" workflow_file="" listing pkgs tests i j problems=0
  while [ "$#" -gt 0 ]; do
    case "$1" in
      --list-file) [ "$#" -ge 2 ] || usage; list_file="$2"; shift 2 ;;
      --defs) [ "$#" -ge 2 ] || usage; defs_file="$2"; shift 2 ;;
      --workflow) [ "$#" -ge 2 ] || usage; workflow_file="$2"; shift 2 ;;
      *) usage ;;
    esac
  done
  : "${workflow_file:=.github/workflows/ci.yml}"
  for f in "${list_file}" "${defs_file}" "${workflow_file}"; do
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

  check_workflow "${workflow_file}"
  problems=$((problems + workflow_problems))
  if [ "${problems}" -gt 0 ]; then exit 1; fi

  plural() { if [ "$1" -eq 1 ]; then echo "$1 test"; else echo "$1 tests"; fi; }
  for i in "${!shard_names[@]}"; do
    n="$(printf '%s\n' "${members[$i]}" | grep -c '^')"
    summary="${summary}${shard_names[$i]} $(plural "${n}"), "
  done
  echo "swarm-shards: ${summary}rest $(plural "${count_rest}"); ${workflow_summary}"
}

case "${1:-}" in
  names) [ "$#" -eq 1 ] || usage; cmd_names ;;
  flags) [ "$#" -eq 2 ] || usage; cmd_flags "$2" ;;
  check) shift; cmd_check "$@" ;;
  *) usage ;;
esac
