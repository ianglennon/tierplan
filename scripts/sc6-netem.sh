#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-or-later
# SPDX-FileCopyrightText: 2026 The TierPlan Authors
#
# SC6, the throttled-link spike of Phase 31 (D-03): runs TestSC6 (internal/tunnel/sc6_test.go,
# build tag sc6) in a container whose loopback has an MTU of 1500 and a netem qdisc, so the
# real hub and a tunneltest agent talk over real TCP, TLS, WebSocket and yamux on a link with
# a known rate, delay and loss, while a DB-sized transfer runs next to a shell and a log
# follow. Each case prints one SC6RESULT line; results go to build/sc6/results.jsonl and the
# container output of each case to build/sc6/logs/.
#
# The container gets NET_ADMIN on its own network namespace only: no --privileged, no host
# network (it has no network at all while it runs), no Docker socket. The test binary is
# mounted read-only. The image is built once from Alpine with iproute2 and ethtool.
#
# Links (lo carries each packet once per direction, so the round trip is twice the delay):
#   fast   8 Mbit/s, 50 ms RTT          (delay 25ms)
#   slow   2 Mbit/s, 150 ms RTT, 1% loss (delay 75ms)
#   vslow  512 kbit/s, 150 ms RTT       (delay 75ms), the floor comparison
#
# Usage: scripts/sc6-netem.sh [--quick] [--prod] [--case LINK:VARIANT:BYTES[:CUT_AT]] [--stage matrix|full|all]
#   --quick  one case, fast x unpaced at 8 MiB, to prove the harness (about a minute)
#   --prod   the phase-gate re-run (D-03): the production pacer (variant prod) and the no-transfer
#            baseline (none) on fast and slow, at 40 MiB, the links in parallel. The lines are
#            appended to build/sc6/results.jsonl, which keeps the matrix it already holds.
#   --case   one case of your choosing, appended to build/sc6/case.jsonl, not to results.jsonl
#   --stage  matrix: links fast and slow x six variants at 40 MiB, plus vslow x d04 and ping
#            at 8 MiB; full: the best variant per link at the 150480559 bytes of the
#            2026-12-06 upstream layer, plus the resume case on slow (needs the matrix
#            results); all (default): matrix, then full. Links run in parallel (each
#            container has its own network namespace); the cases of one link run in turn.
# There is no retry: a case that fails is reported and the script exits non-zero at the end.
set -euo pipefail

cd "$(dirname "$0")/.."

quick=0
prod=0
one_case=""
stage=all
while [ "$#" -gt 0 ]; do
  case "$1" in
    --quick) quick=1 ;;
    --prod) prod=1 ;;
    --case) shift; one_case="${1:?--case needs LINK:VARIANT:BYTES[:CUT_AT]}" ;;
    --stage) shift; stage="${1:?--stage needs matrix, full or all}" ;;
    *) echo "sc6-netem: unknown argument: $1" >&2; exit 2 ;;
  esac
  shift
done
case "$stage" in matrix | full | all) ;; *) echo "sc6-netem: --stage is matrix, full or all" >&2; exit 2 ;; esac

BASE_IMAGE="${SC6_BASE_IMAGE:-alpine:3.24}"
IMAGE="tierplan-sc6-netem:local"
OUT="build/sc6"
RESULTS="${OUT}/results.jsonl"
MATRIX_BYTES=41943040
FULL_BYTES=150480559
VSLOW_BYTES=8388608
RESUME_BYTES="${SC6_RESUME_BYTES:-41943040}"
RESUME_CUT_AT="${SC6_RESUME_CUT_AT:-16777216}"
VARIANTS=(none unpaced d04 ping separate-unpaced separate-ping)

declare -A LINK_DELAY=([fast]=25 [slow]=75 [vslow]=75)
declare -A LINK_RATE=([fast]=8mbit [slow]=2mbit [vslow]=512kbit)
declare -A LINK_LOSS=([fast]=0 [slow]=1 [vslow]=0)

mkdir -p "${OUT}/logs"

# One container per case, named so the trap can stop what is left.
RUN_ID="$$"
cleanup() {
  local ids
  ids="$(docker ps -q --filter "name=sc6-${RUN_ID}-" 2>/dev/null || true)"
  if [ -n "${ids}" ]; then
    # shellcheck disable=SC2086
    docker kill ${ids} >/dev/null 2>&1 || true
  fi
}
trap cleanup EXIT INT TERM

# SC6_NO_BUILD=1 reuses build/sc6/tunnel.test, so several --case runs can start at once.
if [ "${SC6_NO_BUILD:-0}" != 1 ]; then
  echo "sc6-netem: building the test binary" >&2
  CGO_ENABLED=0 go test -c -tags sc6 -o "${OUT}/tunnel.test" ./internal/tunnel
fi

if ! docker image inspect "${IMAGE}" >/dev/null 2>&1; then
  echo "sc6-netem: building ${IMAGE} from ${BASE_IMAGE}" >&2
  printf 'FROM %s\nRUN apk add --no-cache iproute2 ethtool\n' "${BASE_IMAGE}" | docker build -q -t "${IMAGE}" - >/dev/null
fi

seq_no=0
# run_case LINK VARIANT BYTES CUT_AT RESULTS_FILE
run_case() {
  local link="$1" variant="$2" bytes="$3" cut_at="$4" file="$5"
  local d="${LINK_DELAY[$link]}" r="${LINK_RATE[$link]}" l="${LINK_LOSS[$link]}"
  local netem="delay ${d}ms rate ${r} loss ${l}% limit 1000"
  local netem_cut="delay ${d}ms rate ${r} loss 100% limit 1000"
  local tag="${link}-${variant}-${bytes}-${cut_at}"
  local log="${OUT}/logs/${tag}.log"
  seq_no=$((seq_no + 1))
  echo "sc6-netem: ${tag}" >&2
  local status=0
  docker run --rm --name "sc6-${RUN_ID}-${tag}" --cap-add NET_ADMIN --network none \
    -v "${PWD}/${OUT}:/sc6:ro" \
    -e "SC6_LINK=${link}" -e "SC6_VARIANT=${variant}" -e "SC6_BYTES=${bytes}" \
    -e "SC6_INTERACTIVE=1" -e "SC6_CUT_AT=${cut_at}" -e "SC6_CUT_FILE=/tmp/sc6-cut" \
    -e "SC6_NETEM=${netem}" -e "SC6_NETEM_CUT=${netem_cut}" \
    "${IMAGE}" sh -c '
      set -e
      ip link set lo mtu 1500
      ethtool -K lo tso off gso off gro off >/dev/null 2>&1 || echo "sc6: ethtool could not turn offloads off on lo" >&2
      tc qdisc add dev lo root netem ${SC6_NETEM}
      tc qdisc show dev lo >&2
      exec /sc6/tunnel.test -test.run "^TestSC6\$" -test.v -test.timeout 40m
    ' >"${log}" 2>&1 || status=$?
  local line
  line="$(grep '^SC6RESULT ' "${log}" | tail -1 | sed 's/^SC6RESULT //' || true)"
  if [ -z "${line}" ]; then
    echo "sc6-netem: ${tag}: no SC6RESULT line (exit ${status}); see ${log}" >&2
    return 1
  fi
  echo "${line}" >>"${file}"
  echo "${line}"
  [ "${status}" -eq 0 ] || echo "sc6-netem: ${tag}: exit ${status} after the result; see ${log}" >&2
}

# link_group NAME CMD...: run a group of cases in the background, each group to its own file.
pids=()
group_files=()
start_group() {
  local file="$1"
  shift
  : >"${file}"
  group_files+=("${file}")
  ("$@" "${file}") &
  pids+=("$!")
}

wait_groups() {
  local failed=0 pid
  for pid in "${pids[@]}"; do
    wait "${pid}" || failed=1
  done
  pids=()
  local f
  for f in "${group_files[@]}"; do
    cat "${f}" >>"${RESULTS}"
    rm -f "${f}"
  done
  group_files=()
  return "${failed}"
}

matrix_link() { # LINK FILE
  local v rc=0
  for v in "${VARIANTS[@]}"; do
    run_case "$1" "${v}" "${MATRIX_BYTES}" 0 "$2" >/dev/null || rc=1
  done
  return "${rc}"
}

vslow_group() { # FILE
  local rc=0 v
  for v in d04 ping; do
    run_case vslow "${v}" "${VSLOW_BYTES}" 0 "$1" >/dev/null || rc=1
  done
  return "${rc}"
}

# best LINK REGEX: the variant (matching REGEX) that did best on LINK in the matrix: of those
# that completed and passed the D-03 rule (no missed heartbeat, no offline event, shell p95
# within 500 ms of the baseline), the fastest; if none passed, the one with the lowest shell p95.
best() {
  jq -rs --arg l "$1" --arg re "$2" --argjson mb "${MATRIX_BYTES}" '
    ((map(select(.link == $l and .variant == "none")) | first | .shell_p95_ms) // 0) as $base
    | map(select(.link == $l and .bytes == $mb and .variant != "none" and (.variant | test($re)) and .completed))
    | map(. + {pass: (.missed_heartbeats == 0 and .offline_events == 0 and (.shell_p95_ms - $base) <= 500)})
    | ((map(select(.pass)) | sort_by(-.mbit) | first) // (sort_by(.shell_p95_ms) | first)) | .variant // empty
  ' "${RESULTS}"
}

full_link() { # LINK FILE
  local v
  v="$(best "$1" '.*')"
  [ -n "${v}" ] || { echo "sc6-netem: no matrix result for ${1}; run --stage matrix first" >&2; return 1; }
  echo "sc6-netem: full-size variant on ${1}: ${v}" >&2
  run_case "$1" "${v}" "${FULL_BYTES}" 0 "$2" >/dev/null
}

resume_group() { # FILE: the resume case on slow, with the best in-tunnel variant
  local v
  v="$(best slow '^(unpaced|d04|ping)$')"
  [ -n "${v}" ] || { echo "sc6-netem: no matrix result for slow; run --stage matrix first" >&2; return 1; }
  echo "sc6-netem: resume variant on slow: ${v}" >&2
  run_case slow "${v}" "${RESUME_BYTES}" "${RESUME_CUT_AT}" "$1" >/dev/null
}

prod_link() { # LINK FILE
  local rc=0 v
  for v in none prod; do
    run_case "$1" "${v}" "$([ "${v}" = none ] && echo 0 || echo "${MATRIX_BYTES}")" 0 "$2" >/dev/null || rc=1
  done
  return "${rc}"
}

if [ -n "${one_case}" ]; then
  IFS=: read -r c_link c_variant c_bytes c_cut <<<"${one_case}"
  run_case "${c_link}" "${c_variant}" "${c_bytes}" "${c_cut:-0}" "${OUT}/case.jsonl"
  exit 0
fi

if [ "${quick}" -eq 1 ]; then
  : >"${RESULTS}"
  tmp="${OUT}/quick.jsonl"
  : >"${tmp}"
  run_case fast unpaced 8388608 0 "${tmp}" >/dev/null
  cat "${tmp}" >>"${RESULTS}"
  rm -f "${tmp}"
  tail -1 "${RESULTS}"
  exit 0
fi

if [ "${prod}" -eq 1 ]; then
  start_group "${OUT}/g-prod-fast.jsonl" prod_link fast
  start_group "${OUT}/g-prod-slow.jsonl" prod_link slow
  rc=0
  wait_groups || rc=1
  echo "sc6-netem: $(wc -l <"${RESULTS}") result lines in ${RESULTS}" >&2
  exit "${rc}"
fi

rc=0
if [ "${stage}" = matrix ] || [ "${stage}" = all ]; then
  : >"${RESULTS}"
  start_group "${OUT}/g-fast.jsonl" matrix_link fast
  start_group "${OUT}/g-slow.jsonl" matrix_link slow
  start_group "${OUT}/g-vslow.jsonl" vslow_group
  wait_groups || rc=1
fi
if [ "${stage}" = full ] || [ "${stage}" = all ]; then
  start_group "${OUT}/g-full-fast.jsonl" full_link fast
  start_group "${OUT}/g-full-slow.jsonl" full_link slow
  start_group "${OUT}/g-resume.jsonl" resume_group
  wait_groups || rc=1
fi
echo "sc6-netem: $(wc -l <"${RESULTS}") result lines in ${RESULTS}" >&2
exit "${rc}"
