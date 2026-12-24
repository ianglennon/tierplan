#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# SPDX-FileCopyrightText: 2026 The TierPlan Authors
#
# The real-certificate HTTPS UAT (HARD-04): the hand run of Phase 28 as one command. It
# checks the Cloudflare token, builds the images from HEAD, starts a throwaway Docker swarm
# (one privileged docker:29-dind container), installs TierPlan in it from the stack file in
# docs/install-in-swarm.md, switches ingress on, orders ONE production Let's Encrypt
# certificate for a labelled stack's hostname and ONE for TierPlan's own route, checks what
# is served for each from this machine (curl with the system roots, then the issuer of the
# certificate), measures the self route's restart window, and removes everything it made.
#
#   scripts/uat-https.sh [run]      the real UAT: production certificates, two orders in all
#   scripts/uat-https.sh rehearse   everything up to the first order; no Cloudflare call
#   scripts/uat-https.sh down       tear the throwaway host down (what UAT_KEEP=1 leaves)
#
# Helpers, pure functions of their arguments with no network (scripts/test-scripts.sh):
#   token-ok <json-file>            a Cloudflare token-verify answer is active and not about to lapse
#   token-path-ok <path>            a token file outside the work tree, or one git ignores
#   scan-names <dir> <token-file>   no token-shaped file name and no file holding the token
#   window-of <log> <ready-ms>      milliseconds from readiness to the first 200 in a probe log
#   ledger-ok <ledger> <host>...    none of the hostnames has a production order on record in the ledger
#   ledger-claim <ledger> <host>    records the hostname in the ledger, or fails when it is already there
#
# Environment (all optional):
#   UAT_CF_TOKEN_FILE      the Cloudflare token file, default tokens/cf. It needs Zone:DNS:Edit and
#                          Zone:Zone:Read for UAT_DOMAIN. The token is read only into a header that
#                          never touches a command line, a log or the evidence.
#   UAT_DOMAIN             the registered domain the hostnames sit under, default homelab.org.uk
#   UAT_PREFIX             the hostnames are ${UAT_PREFIX}-app.${UAT_DOMAIN} and
#                          ${UAT_PREFIX}-self.${UAT_DOMAIN}, default uat36. One production order is
#                          made per hostname and never repeated, in this run or any later one: each
#                          hostname is written to the order ledger just before its order, and a run
#                          that finds a hostname there stops (exit 3) before it builds anything. After
#                          a run that ordered, use a new prefix.
#   UAT_LEDGER             the order ledger, one hostname per line, default .devdata/uat-https-orders.ledger.
#                          It lives outside the evidence and the throwaway host, so neither a rerun nor a
#                          teardown forgets an order. Production runs only: a staging run neither reads
#                          nor writes it.
#   UAT_EVIDENCE           where the evidence goes, default .devdata/uat-https
#   UAT_MIN_TOKEN_HOURS    the run stops before it builds anything when the token lapses sooner, default 48
#   UAT_PORT               the loopback port TierPlan's 7480 is published on, default 7536
#   UAT_MAX_FAILED_ATTEMPTS how many failed attempts in a row end an order (default 2). TierPlan retries a
#                          failed attempt itself (1 minute, then 10); each failure's evidence is kept.
#   UAT_ORDER_DEADLINE     seconds to wait for one hostname's certificate (default 900)
#   UAT_KEEP               set to 1 to keep the host up after a successful run (tear it down with `down`)
#   UAT_ISSUER             production (default) or staging. staging is for diagnosing a failed run against Let's
#                          Encrypt's staging directory, which has its own limits. TierPlan never serves a staging
#                          certificate, so each hostname's run ends when its DNS is proven: no served check, no
#                          restart window, and never the "Real certificates:" line.
#   UAT_SKIP_BUILD         set to 1 to reuse the images a previous run built (debugging only)
#
# Exit codes: 0 passed, 1 a step failed, 2 usage or a missing tool, 3 a guard refused before anything
# was built (the token is not usable, or a hostname already had its production order), 4 a production
# order failed (its hostname was withdrawn first), 5 the evidence holds the token or a token-shaped name.
set -euo pipefail

cd "$(dirname "$0")/.."
ROOT="$(pwd)"

# ---------------------------------------------------------------------------------------
# Helpers: pure, no network. They run before anything else is looked at.
# ---------------------------------------------------------------------------------------

# token-ok JSON-FILE: the answer of Cloudflare's token verify call. The token must be active,
# and when it has an expiry it must be at least UAT_MIN_TOKEN_HOURS (default 48) away.
token_ok() {
  local file="${1:-}" hours="${UAT_MIN_TOKEN_HOURS:-48}" status exp exp_s now_s
  [ -f "${file}" ] || { echo "uat-https: token-ok: no such file: ${file}" >&2; return 1; }
  status="$(jq -er '.result.status' "${file}" 2>/dev/null)" || { echo "uat-https: the token verify answer has no status" >&2; return 1; }
  if [ "${status}" != "active" ]; then
    echo "uat-https: the token is not active (status ${status})" >&2
    return 1
  fi
  exp="$(jq -r '.result.expires_on // empty' "${file}" 2>/dev/null)" || return 1
  if [ -z "${exp}" ]; then
    echo "uat-https: token ok: active, no expiry"
    return 0
  fi
  exp_s="$(date -u -d "${exp}" +%s 2>/dev/null)" || { echo "uat-https: the token's expires_on is not a date: ${exp}" >&2; return 1; }
  now_s="$(date -u +%s)"
  if [ $((exp_s - now_s)) -lt $((hours * 3600)) ]; then
    echo "uat-https: the token expires ${exp}, sooner than ${hours} hours from now" >&2
    return 1
  fi
  echo "uat-https: token ok: active, expires_on ${exp}"
}

# token-path-ok PATH: a token file inside the work tree must be ignored by git, or it could
# be committed. A file outside the work tree is fine.
token_path_ok() {
  local path="${1:-}" abs top
  [ -n "${path}" ] || { echo "uat-https: token-path-ok: no path" >&2; return 1; }
  abs="$(realpath -- "${path}" 2>/dev/null)" || { echo "uat-https: the token file does not exist" >&2; return 1; }
  [ -f "${abs}" ] || { echo "uat-https: the token path is not a file" >&2; return 1; }
  top="$(git rev-parse --show-toplevel 2>/dev/null || true)"
  case "${abs}" in
    "${top}"/*)
      if ! git check-ignore -q -- "${abs}"; then
        echo "uat-https: the token file is inside the work tree and git does not ignore it" >&2
        return 1
      fi
      ;;
  esac
}

# scan-names DIR TOKEN-FILE: no file or directory name under DIR holds a token-shaped string
# (40 or more of A-Z a-z 0-9 _ -), and no file under DIR holds the token. Prints file names
# only, with a token-shaped run in a name masked, never a file's content.
scan_names() {
  local dir="${1:-}" tokfile="${2:-}" pat hits=0 rel hit
  [ -d "${dir}" ] || { echo "uat-https: scan-names: no such directory: ${dir}" >&2; return 1; }
  [ -f "${tokfile}" ] || { echo "uat-https: scan-names: no such token file" >&2; return 1; }
  while IFS= read -r rel; do
    [ -n "${rel}" ] || continue
    if printf '%s' "${rel}" | grep -Eq '[A-Za-z0-9_-]{40}'; then
      echo "uat-https: token-shaped file name: $(printf '%s' "${rel}" | sed -E 's/[A-Za-z0-9_-]{40,}/<token-shaped>/g')" >&2
      hits=$((hits + 1))
    fi
  done < <(find "${dir}" -mindepth 1 -printf '%P\n')
  pat="$(mktemp)"
  tr -d '[:space:]' <"${tokfile}" >"${pat}"
  if [ ! -s "${pat}" ]; then
    rm -f "${pat}"
    echo "uat-https: scan-names: the token file is empty, so nothing could be searched for" >&2
    return 1
  fi
  printf '\n' >>"${pat}"
  while IFS= read -r hit; do
    [ -n "${hit}" ] || continue
    echo "uat-https: file holds the token: ${hit}" >&2
    hits=$((hits + 1))
  done < <(grep -rlF -f "${pat}" -- "${dir}" 2>/dev/null || true)
  rm -f "${pat}"
  [ "${hits}" -eq 0 ]
}

# window-of LOG READY-MS: LOG holds one "<epoch ms> <http code>" line per probe. Prints the
# milliseconds from READY-MS to the first 200 at or after it, and 0 when the first probe at or
# after READY-MS already read 200 (the route never stopped answering). Fails when no 200 follows.
window_of() {
  local log="${1:-}" ready="${2:-}"
  [ -f "${log}" ] || { echo "uat-https: window-of: no such log: ${log}" >&2; return 1; }
  case "${ready}" in '' | *[!0-9]*) echo "uat-https: window-of: ready-ms must be a number" >&2; return 1 ;; esac
  awk -v ready="${ready}" '
    $1 >= ready {
      if (!seen) { seen = 1; if ($2 == 200) { print 0; found = 1; exit } }
      if ($2 == 200) { print $1 - ready; found = 1; exit }
    }
    END { exit found ? 0 : 1 }' "${log}" || { echo "uat-https: no 200 follows readiness in ${log}" >&2; return 1; }
}

# ledger-ok LEDGER HOST...: the order ledger lists one hostname per line (lines starting with #
# are comments). Fails, naming each hostname that is already there. A missing ledger is an empty one.
ledger_ok() {
  local ledger="${1:-}" host bad=0
  [ -n "${ledger}" ] || { echo "uat-https: ledger-ok: no ledger path" >&2; return 1; }
  shift
  [ "$#" -gt 0 ] || { echo "uat-https: ledger-ok: no hostname" >&2; return 1; }
  for host in "$@"; do
    if grep -qxF -- "${host}" "${ledger}" 2>/dev/null; then
      echo "uat-https: ${host} already had a production order (see ${ledger}); use a new UAT_PREFIX" >&2
      bad=1
    fi
  done
  [ "${bad}" -eq 0 ]
}

# ledger-claim LEDGER HOST: records HOST just before its order is made, whether or not the order
# later succeeds. Fails when HOST is already there or the ledger cannot be written.
ledger_claim() {
  local ledger="${1:-}" host="${2:-}"
  [ -n "${ledger}" ] && [ -n "${host}" ] || { echo "uat-https: ledger-claim: usage: ledger-claim LEDGER HOST" >&2; return 1; }
  ledger_ok "${ledger}" "${host}" || return 1
  mkdir -p "$(dirname -- "${ledger}")" && printf '%s\n' "${host}" >>"${ledger}" \
    || { echo "uat-https: could not write the order ledger ${ledger}" >&2; return 1; }
}

# order_failed STATE FAILURES...: the one order of a hostname has failed for good. TierPlan's issuance governor
# retries a failed attempt on Let's Encrypt's own schedule (1 minute, then 10, internal/acme/ledger.go), and those
# retries are part of the same order: the harness never orders a hostname again itself. A failed attempt is
# therefore kept as evidence (attempt_failed) and waited out; the order has failed once UAT_MAX_FAILED_ATTEMPTS
# attempts in a row failed (default 2, about 2 minutes in: the retry comes a minute after the first failure), or at
# the deadline (UAT_ORDER_DEADLINE seconds).
order_failed() {
  [ "${2:-0}" -ge "${MAX_FAILED_ATTEMPTS:-${UAT_MAX_FAILED_ATTEMPTS:-2}}" ]
}

# attempt_failed STATE FAILURES STAGING FLAG: a failed attempt the governor will retry.
attempt_failed() {
  case "$1" in failed | renewal_failed) return 0 ;; esac
  [ "${2:-0}" != 0 ] || [ "${4:-ok}" = error ]
}

mode="${1:-run}"
case "${mode}" in
  token-ok) shift; token_ok "$@"; exit $? ;;
  token-path-ok) shift; token_path_ok "$@"; exit $? ;;
  scan-names) shift; scan_names "$@"; exit $? ;;
  window-of) shift; window_of "$@"; exit $? ;;
  ledger-ok) shift; ledger_ok "$@"; exit $? ;;
  ledger-claim) shift; ledger_claim "$@"; exit $? ;;
  attempt-failed) shift; attempt_failed "$@"; exit $? ;;
  order-failed) shift; order_failed "$@"; exit $? ;;
  run | rehearse | down) ;;
  *)
    echo "usage: $0 [run|rehearse|down]   (helpers: token-ok, token-path-ok, scan-names, window-of, ledger-ok, ledger-claim, attempt-failed, order-failed)" >&2
    exit 2
    ;;
esac

# ---------------------------------------------------------------------------------------
# Settings
# ---------------------------------------------------------------------------------------
CF_TOKEN_FILE="${UAT_CF_TOKEN_FILE:-tokens/cf}"
DOMAIN="${UAT_DOMAIN:-homelab.org.uk}"
PREFIX="${UAT_PREFIX:-uat36}"
EVIDENCE="${UAT_EVIDENCE:-.devdata/uat-https}"
LEDGER="${UAT_LEDGER:-${ROOT}/.devdata/uat-https-orders.ledger}"
PORT="${UAT_PORT:-7536}"
KEEP="${UAT_KEEP:-}"
MAX_FAILED_ATTEMPTS="${UAT_MAX_FAILED_ATTEMPTS:-2}"
ORDER_DEADLINE="${UAT_ORDER_DEADLINE:-900}"
SKIP_BUILD="${UAT_SKIP_BUILD:-}"
ISSUER="${UAT_ISSUER:-production}"
case "${ISSUER}" in production | staging) ;; *) echo "uat-https: UAT_ISSUER must be production or staging" >&2; exit 2 ;; esac
# Checked here, before the ledger claim: a bad value would otherwise end an order at once (0) or never (abc),
# and either way spend a production hostname.
case "${MAX_FAILED_ATTEMPTS}" in '' | *[!0-9]* | 0) echo "uat-https: UAT_MAX_FAILED_ATTEMPTS must be a whole number of at least 1" >&2; exit 2 ;; esac
case "${ORDER_DEADLINE}" in '' | *[!0-9]* | 0) echo "uat-https: UAT_ORDER_DEADLINE must be a whole number of seconds, at least 1" >&2; exit 2 ;; esac
APP_HOST="${PREFIX}-app.${DOMAIN}"
SELF_HOST="${PREFIX}-self.${DOMAIN}"
APP_STACK="${PREFIX}app"
PLAIN_STACK="${PREFIX}plain"

RIG=tp-uat-https
RIG_LABEL=tierplan.uat-https=true
DIND_IMAGE=docker:29-dind
TP_STACK=tierplan # the stack TierPlan itself is deployed as; its service is tierplan_tierplan

# Everything this script writes is private to its user: the admin password file and the work
# directory hold secrets of the throwaway host.
umask 077
case "${EVIDENCE}" in /*) ;; *) EVIDENCE="${ROOT}/${EVIDENCE}" ;; esac
mkdir -p "${EVIDENCE}"
WORK="$(mktemp -d)"

DIND_IP=""
PUB=""
BASE=""
CSRF=""
ENV_ID=""
HTTP_CODE=""
API_BODY=""
SUCCESS=""
TORN_DOWN=""
BEFORE_TAKEN="" # set once this run has recorded the dev swarm's containers; only then may it compare them
OWNED="" # set once this run has started the throwaway host; only then may it tear it down
SHA8="$(git rev-parse --short=8 HEAD 2>/dev/null || echo unknown)"

step() {
  printf '%s %s\n' "$(date -u +%H:%M:%SZ)" "$*" >>"${EVIDENCE}/steps.txt"
  printf 'uat-https: %s\n' "$*"
}

die() {
  local code="$1"
  shift
  step "FAIL: $*"
  printf 'uat-https: %s\n' "$*" >&2
  exit "${code}"
}

# claim_order HOST: on the production issuer, writes HOST to the order ledger right before its order
# is made, and refuses (exit 3) when it is already there. A staging run never touches the ledger.
claim_order() {
  [ "${ISSUER}" = production ] || return 0
  ledger_claim "${LEDGER}" "$1" || die 3 "$1 is not ordered: it already had a production order, or the ledger could not be written (${LEDGER})"
  step "order ledger: $1 recorded before its production order"
}

# poll SECONDS WHAT COMMAND...: runs the command once a second until it succeeds, or gives up
# and says what it was waiting for. Never a fixed sleep.
poll() {
  local deadline="$1" what="$2" i
  shift 2
  for ((i = 0; i < deadline; i++)); do
    if "$@" >/dev/null 2>&1; then
      return 0
    fi
    sleep 1
  done
  step "gave up waiting for ${what} after ${deadline}s"
  return 1
}

rig() { docker exec "${RIG}" "$@"; }
rig_i() { docker exec -i "${RIG}" "$@"; } # for a command that reads its standard input
rig_exists() { docker container inspect "${RIG}" >/dev/null 2>&1; }
tp_cid() { rig docker ps -q --filter name=tierplan_tierplan --filter status=running 2>/dev/null | head -n 1; }
devswarm_list() { docker ps -a --filter name=tierplan-dev- --format '{{.Names}} {{.ID}}' | sort; }

# ---------------------------------------------------------------------------------------
# API calls to the throwaway TierPlan, over its own certificate and nothing else
# ---------------------------------------------------------------------------------------

# api METHOD PATH [BODY] sets HTTP_CODE and API_BODY. The body goes in on stdin, so a body that
# holds a secret never appears on a command line. Not run in a subshell.
api() {
  local method="$1" path="$2" body="${3-}"
  local -a args=(-sS -o "${WORK}/api.out" -w '%{http_code}' --max-time 60 --cacert "${EVIDENCE}/server.crt"
    -b "${WORK}/jar" -c "${WORK}/jar" -X "${method}" -H "Origin: ${PUB}")
  [ -n "${CSRF}" ] && args+=(-H "X-CSRF-Token: ${CSRF}")
  : >"${WORK}/api.out"
  if [ -n "${body}" ]; then
    HTTP_CODE="$(printf '%s' "${body}" | curl "${args[@]}" -H 'Content-Type: application/json' --data-binary @- "${BASE}${path}")" || true
  else
    HTTP_CODE="$(curl "${args[@]}" "${BASE}${path}" </dev/null)" || true
  fi
  API_BODY="$(cat "${WORK}/api.out")"
}

api_up() { curl -sS -o /dev/null --max-time 5 --cacert "${EVIDENCE}/server.crt" "${PUB}/healthz" >/dev/null 2>&1; }

# api_ok WHAT METHOD PATH [BODY]: a call that must answer 2xx.
api_ok() {
  local what="$1"
  shift
  api "$@"
  case "${HTTP_CODE}" in
    2??) ;;
    *) die 1 "${what}: HTTP ${HTTP_CODE} $(printf '%s' "${API_BODY}" | jq -r '.type // empty' 2>/dev/null)" ;;
  esac
}

login() {
  local pw
  pw="$(cat "${EVIDENCE}/admin-password")"
  rm -f "${WORK}/jar"
  CSRF=""
  api POST /api/auth/login "$(UAT_PW="${pw}" jq -nc '{username:"admin",password:env.UAT_PW}')"
  [ "${HTTP_CODE}" = 200 ] || return 1
  CSRF="$(printf '%s' "${API_BODY}" | jq -r .csrfToken)"
  [ -n "${CSRF}" ] && [ "${CSRF}" != null ]
}

# wait_job PATH WHAT SECONDS: reads a job until it ends; fails when it does not end done.
wait_job() {
  local path="$1" what="$2" deadline="$3" i state=""
  for ((i = 0; i < deadline; i++)); do
    api GET "${path}"
    state="$(printf '%s' "${API_BODY}" | jq -r '.state // empty' 2>/dev/null || true)"
    case "${state}" in
      done) return 0 ;;
      failed | cancelled) step "${what}: the job ended ${state}"; return 1 ;;
    esac
    sleep 1
  done
  step "${what}: the job did not end within ${deadline}s"
  return 1
}

# ---------------------------------------------------------------------------------------
# Teardown: the stacks, the domain and the route through the API first, then the host
# ---------------------------------------------------------------------------------------
teardown_api() {
  local id name
  [ -f "${EVIDENCE}/server.crt" ] && [ -f "${EVIDENCE}/admin-password" ] && [ -n "${PUB}" ] || return 0
  api_up || { step "teardown: TierPlan does not answer, so its records go with the host"; return 0; }
  login || { step "teardown: could not sign in, so its records go with the host"; return 0; }
  api GET /api/environments
  ENV_ID="$(printf '%s' "${API_BODY}" | jq -r '[.items[]? | select(.name == "uat-https")][0].id // empty' 2>/dev/null || true)"
  [ -n "${ENV_ID}" ] || return 0
  api GET "/api/env/${ENV_ID}/ingress/status"
  if [ "$(printf '%s' "${API_BODY}" | jq -r '.selfRoute.on // false' 2>/dev/null || echo false)" = true ]; then
    api DELETE "/api/env/${ENV_ID}/ingress/self"
    step "teardown: TierPlan's own route switched off (HTTP ${HTTP_CODE})"
  fi
  api GET "/api/env/${ENV_ID}/stacks"
  while IFS=$'\t' read -r id name; do
    [ -n "${id}" ] || continue
    case "${name}" in "${APP_STACK}" | "${PLAIN_STACK}") ;; *) continue ;; esac
    api POST "/api/env/${ENV_ID}/stacks/${id}/remove" "$(jq -nc --arg n "${name}" '{confirmName:$n,volumes:[],keepDefinition:false}')"
    step "teardown: stack ${name} removed (HTTP ${HTTP_CODE})"
    if [ "${HTTP_CODE}" = 202 ]; then
      wait_job "/api/env/${ENV_ID}/stacks/${id}/deploys/$(printf '%s' "${API_BODY}" | jq -r .jobId)" "removing ${name}" 60 || true
    fi
    api GET "/api/env/${ENV_ID}/stacks"
  done < <(printf '%s' "${API_BODY}" | jq -r '.items[]? | [.id, .name] | @tsv' 2>/dev/null || true)
  api GET "/api/env/${ENV_ID}/ingress/domains"
  while IFS= read -r id; do
    [ -n "${id}" ] || continue
    api DELETE "/api/env/${ENV_ID}/ingress/domains/${id}"
    step "teardown: domain ${DOMAIN} deleted (HTTP ${HTTP_CODE})"
  done < <(printf '%s' "${API_BODY}" | jq -r --arg d "${DOMAIN}" '.items[]? | select(.suffix == $d) | .id' 2>/dev/null || true)
}

teardown() {
  [ -z "${TORN_DOWN}" ] || return 0
  TORN_DOWN=1
  if ! rig_exists; then
    step "teardown: no ${RIG} to remove"
    return 0
  fi
  DIND_IP="${DIND_IP:-$(docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' "${RIG}" 2>/dev/null || true)}"
  if [ -n "${DIND_IP}" ]; then
    PUB="https://${DIND_IP}:7480"
    BASE="${PUB}"
  fi
  teardown_api || true
  docker rm -f -v "${RIG}" >/dev/null 2>&1 || step "teardown: could not remove ${RIG}"
  step "teardown: ${RIG} removed"
}

check_devswarm() {
  # Only a run that recorded the dev swarm before its own work may judge it afterwards: a snapshot
  # left by an earlier run says nothing about this one.
  [ -n "${BEFORE_TAKEN}" ] && [ -f "${EVIDENCE}/dev-swarm-before.txt" ] || return 0
  devswarm_list >"${EVIDENCE}/dev-swarm-after.txt"
  if cmp -s "${EVIDENCE}/dev-swarm-before.txt" "${EVIDENCE}/dev-swarm-after.txt"; then
    step "the dev swarm's tierplan-dev-* containers are unchanged"
  else
    step "FAIL: the dev swarm's tierplan-dev-* containers differ from before the run"
    return 1
  fi
}

on_exit() {
  local rc=$? jobs_left
  trap - EXIT
  # The restart window's probe and readiness loops run in the background: stop them before anything else.
  jobs_left="$(jobs -p)"
  # shellcheck disable=SC2086 # the job ids are numbers, one per word
  [ -z "${jobs_left}" ] || kill ${jobs_left} 2>/dev/null || true
  if [ "${mode}" != down ] && [ -n "${KEEP}" ] && [ -n "${SUCCESS}" ] && [ "${rc}" -eq 0 ]; then
    step "kept: ${RIG} stays up (UAT_KEEP=1); tear it down with: scripts/uat-https.sh down"
  elif [ "${mode}" = down ] || [ -n "${OWNED}" ]; then
    teardown || true
  fi
  check_devswarm || rc=1
  # A run that stopped early still ends with the evidence scan.
  if [ "${mode}" = run ] && [ -z "${SUCCESS}" ] && [ -f "${CF_TOKEN_FILE}" ] && ! scan_names "${EVIDENCE}" "${CF_TOKEN_FILE}"; then
    [ "${rc}" -ne 0 ] || rc=5
  fi
  rm -rf "${WORK}"
  exit "${rc}"
}
trap on_exit EXIT
# A signal ends the run through the EXIT trap too, so it reaps the background loops and tears down.
trap 'exit 130' INT
trap 'exit 143' TERM

# ---------------------------------------------------------------------------------------
# Steps shared by rehearse and run
# ---------------------------------------------------------------------------------------
need_tools() {
  local t
  for t in docker jq openssl curl make git tar awk timeout; do
    command -v "${t}" >/dev/null 2>&1 || die 2 "${t} is not installed"
  done
  docker info >/dev/null 2>&1 || die 2 "the Docker engine does not answer"
  [ "$(docker version --format '{{.Server.Arch}}')" = amd64 ] || die 2 "this harness builds linux/amd64 images only"
}

# The Cloudflare token check: first thing in the real run, before anything is built.
token_check() {
  local code
  if ! token_path_ok "${CF_TOKEN_FILE}"; then
    step "FAIL: the token file ${CF_TOKEN_FILE} is not usable"
    exit 3
  fi
  code="$(curl -sS -o "${WORK}/token-verify.json" -w '%{http_code}' --max-time 30 \
    -H @<(printf 'Authorization: Bearer %s\n' "$(tr -d '[:space:]' <"${CF_TOKEN_FILE}")") \
    https://api.cloudflare.com/client/v4/user/tokens/verify)" || code=000
  step "token check: HTTP ${code}, $(jq -c '.result | {status, expires_on}' "${WORK}/token-verify.json" 2>/dev/null || echo 'no readable answer')"
  if ! token_ok "${WORK}/token-verify.json"; then
    step "FAIL: the Cloudflare token is not active or lapses within ${UAT_MIN_TOKEN_HOURS:-48} hours; nothing was built or ordered"
    exit 3
  fi
}

build_images() {
  if [ -n "${SKIP_BUILD}" ]; then
    step "build skipped (UAT_SKIP_BUILD): the images of an earlier run are reused"
  else
    step "building the server, agent and ingress images from ${SHA8}"
    make e2e-image agent-image ingress-image >"${EVIDENCE}/build.log" 2>&1 || die 1 "the image build failed; see ${EVIDENCE}/build.log"
  fi
  {
    echo "commit $(git rev-parse HEAD)$(git diff --quiet HEAD -- 2>/dev/null || echo ' (tree not clean)')"
    docker image inspect --format '{{index .RepoTags 0}} {{.Id}}' tierplan:e2e tierplan-agent:dev tierplan-ingress:dev
  } >"${EVIDENCE}/images.txt"
  step "images built from ${SHA8} (images.txt)"
}

load_image() { # LOCAL-TAG INNER-TAG
  docker save "$1" | rig_i docker load >/dev/null
  rig docker tag "$1" "$2"
}

rig_up() {
  rig_exists && die 2 "${RIG} already exists; run: scripts/uat-https.sh down"
  step "starting the throwaway swarm host ${RIG}"
  docker run -d --privileged --name "${RIG}" --hostname "${RIG}" --label "${RIG_LABEL}" \
    --add-host ghcr.io:127.0.0.1 -e DOCKER_TLS_CERTDIR= -p "127.0.0.1:${PORT}:7480" "${DIND_IMAGE}" >/dev/null \
    || die 1 "could not start ${RIG} (is port ${PORT} free?)"
  OWNED=1
  poll 90 "the engine in ${RIG}" rig docker info || die 1 "the engine in ${RIG} did not start"
  DIND_IP="$(docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' "${RIG}")"
  [ -n "${DIND_IP}" ] || die 1 "${RIG} has no address"
  PUB="https://${DIND_IP}:7480"
  BASE="${PUB}"
  rig docker swarm init --advertise-addr "${DIND_IP}" >/dev/null || die 1 "docker swarm init failed in ${RIG}"
  load_image tierplan:e2e "ghcr.io/ianglennon/tierplan:uat-${SHA8}"
  docker save tierplan-agent:dev | rig_i docker load >/dev/null
  docker save tierplan-ingress:dev | rig_i docker load >/dev/null
  if docker image inspect traefik/whoami:v1.10 >/dev/null 2>&1; then
    docker save traefik/whoami:v1.10 | rig_i docker load >/dev/null
  fi
  step "${RIG} is a one-node swarm at ${DIND_IP}, with the images loaded"
}

# The stack file is the one in docs/install-in-swarm.md, with this build's image and this node, and
# with the check for new TierPlan releases off (TIERPLAN_RELEASE_CHECK=off).
write_stack_file() {
  awk '/^## The stack file/ { s = 1; next } s && /^```yaml/ { b = 1; next } s && b && /^```/ { exit } s && b { print }' docs/install-in-swarm.md \
    | sed -e "s#image: ghcr.io/ianglennon/tierplan:.*#image: ghcr.io/ianglennon/tierplan:uat-${SHA8}\n    environment:\n      TIERPLAN_RELEASE_CHECK: \"off\"#" -e "s/NODE-HOSTNAME/${RIG}/" \
      >"${EVIDENCE}/tierplan.yml"
  grep -q "uat-${SHA8}" "${EVIDENCE}/tierplan.yml" && grep -q "${RIG}" "${EVIDENCE}/tierplan.yml" \
    && grep -q 'TIERPLAN_RELEASE_CHECK: "off"' "${EVIDENCE}/tierplan.yml" \
    || die 1 "could not read the stack file out of docs/install-in-swarm.md"
}

# The same file with the lines the card of TierPlan's own route shows (docs/install-in-swarm.md).
write_self_stack_file() {
  awk '/^    deploy:/ && !done { print "    networks:"; print "      - tierplan-self"; done = 1 } { print }
       END { print ""; print "networks:"; print "  tierplan-self:"; print "    external: true" }' \
    "${EVIDENCE}/tierplan.yml" >"${EVIDENCE}/tierplan-self.yml"
}

stack_deploy() { # FILE
  rig_i sh -c 'cat > /tmp/tierplan-stack.yml' <"$1"
  rig docker stack deploy -c /tmp/tierplan-stack.yml "${TP_STACK}" >/dev/null 2>&1 || die 1 "docker stack deploy of TierPlan failed"
}

tp_healthy() { [ -n "$(rig docker ps -q --filter name=tierplan_tierplan --filter health=healthy 2>/dev/null)" ]; }

# new_task_healthy OLD-CONTAINER-ID: a running TierPlan task other than OLD, and healthy.
new_task_healthy() {
  local cid
  cid="$(tp_cid)"
  [ -n "${cid}" ] && [ "${cid}" != "$1" ] && tp_healthy
}

fetch_cert() {
  local cid
  cid="$(tp_cid)"
  [ -n "${cid}" ] || return 1
  rig docker cp "${cid}:/data/tls/server.crt" - | tar -xOf - >"${EVIDENCE}/server.crt.new" || return 1
  grep -q 'BEGIN CERTIFICATE' "${EVIDENCE}/server.crt.new" || return 1
  mv "${EVIDENCE}/server.crt.new" "${EVIDENCE}/server.crt"
}

install_tierplan() {
  local cid token pw code
  write_stack_file
  stack_deploy "${EVIDENCE}/tierplan.yml"
  poll 120 "TierPlan to turn healthy" tp_healthy || die 1 "TierPlan did not turn healthy"
  fetch_cert || die 1 "could not read TierPlan's certificate from its data volume"
  cid="$(tp_cid)"
  # Setup goes over the published loopback port: the first certificate covers 127.0.0.1.
  token="$(rig docker exec "${cid}" /usr/local/bin/tierplan setup-token)" || die 1 "could not read the setup token"
  pw="$(openssl rand -hex 16)"
  printf '%s' "${pw}" >"${EVIDENCE}/admin-password"
  chmod 600 "${EVIDENCE}/admin-password"
  # The secrets reach jq through its environment, never its command line.
  code="$(printf '%s' "$(UAT_TOKEN="${token}" UAT_PW="${pw}" UAT_URL="${PUB}" jq -nc \
    '{token:env.UAT_TOKEN,username:"admin",password:env.UAT_PW,instanceName:"UAT HTTPS",publicUrl:env.UAT_URL}')" \
    | curl -sS -o "${WORK}/setup.json" -w '%{http_code}' --max-time 60 --cacert "${EVIDENCE}/server.crt" \
      -H 'Content-Type: application/json' --data-binary @- "https://127.0.0.1:${PORT}/api/setup/complete")" || code=000
  [ "${code}" = 200 ] || die 1 "setup answered HTTP ${code}"
  step "setup done: admin, public URL ${PUB}"
  # The certificate takes the public URL's host at the next start; restart so the API calls verify it.
  rig docker service update --force --detach=true "${TP_STACK}_tierplan" >/dev/null 2>&1 || die 1 "could not restart TierPlan"
  poll 120 "the restarted TierPlan task to turn healthy" new_task_healthy "${cid}" || die 1 "TierPlan did not come back after setup"
  fetch_cert || die 1 "could not read TierPlan's certificate after setup"
  openssl x509 -in "${EVIDENCE}/server.crt" -noout -ext subjectAltName | grep -q "${DIND_IP}" \
    || die 1 "TierPlan's certificate does not name ${DIND_IP}"
  poll 60 "TierPlan at ${PUB}" api_up || die 1 "TierPlan does not answer at ${PUB} over its own certificate"
  login || die 1 "could not sign in"
  step "TierPlan answers at ${PUB} over its own certificate (server.crt), no -k"
}

add_swarm() {
  local cmd image tag
  api_ok "adding the swarm environment" POST /api/environments '{"kind":"agent","name":"uat-https"}'
  ENV_ID="$(printf '%s' "${API_BODY}" | jq -r .id)"
  image="$(printf '%s' "${API_BODY}" | jq -r .install.image)"
  tag="${image##*:}"
  cmd="$(printf '%s' "${API_BODY}" | jq -r .install.swarm.command)"
  # The release names resolve to this host, so the images built here stand in for them.
  rig docker tag tierplan-agent:dev "${image}"
  rig docker tag tierplan-ingress:dev "ghcr.io/ianglennon/tierplan-ingress:${tag}"
  printf '%s\n' "${cmd}" | rig_i sh >/dev/null 2>&1 || die 1 "the agent install command failed"
  poll 120 "the agent to connect" env_online || die 1 "the agent did not connect"
  step "swarm environment ${ENV_ID} online, agent image ${image}"
}

env_online() {
  api GET /api/environments
  [ "$(printf '%s' "${API_BODY}" | jq -r --arg e "${ENV_ID}" '.items[]? | select(.id == $e) | .status.state')" = online ]
}

ingress_ready() {
  api GET "/api/env/${ENV_ID}/ingress/status"
  printf '%s' "${API_BODY}" | jq -e '.enabled == true and .nodes.expected >= 1 and .nodes.ready == .nodes.expected' >/dev/null
}

enable_ingress() {
  local job
  api_ok "switching ingress on" POST "/api/env/${ENV_ID}/ingress/enable" '{}'
  job="$(printf '%s' "${API_BODY}" | jq -r .jobId)"
  wait_job "/api/env/${ENV_ID}/ingress/jobs/${job}" "the ingress job" 180 || die 1 "the ingress job did not finish"
  poll 180 "a connected proxy node" ingress_ready || die 1 "no proxy node became ready"
  step "ingress is on, the proxy node is ready"
}

# create_stack NAME COMPOSE: creates the stack and sets STACK_ID.
STACK_ID=""
create_stack() {
  local name="$1" compose="$2"
  api_ok "creating stack ${name}" POST "/api/env/${ENV_ID}/stacks" "$(jq -nc --arg n "${name}" --arg c "${compose}" '{name:$n,compose:$c}')"
  STACK_ID="$(printf '%s' "${API_BODY}" | jq -r .id)"
}

# deploy_stack: deploys the draft of STACK_ID. Sets HTTP_CODE; on 202 waits for the job.
deploy_stack() {
  local version job
  api_ok "reading the draft" GET "/api/env/${ENV_ID}/stacks/${STACK_ID}/draft"
  version="$(printf '%s' "${API_BODY}" | jq -r .version)"
  api POST "/api/env/${ENV_ID}/stacks/${STACK_ID}/deploys" "$(jq -nc --argjson v "${version}" '{draftVersion:$v}')"
  [ "${HTTP_CODE}" = 202 ] || return 1
  job="$(printf '%s' "${API_BODY}" | jq -r .jobId)"
  wait_job "/api/env/${ENV_ID}/stacks/${STACK_ID}/deploys/${job}" "the stack deploy" 180
}

app_compose() { # labelled
  printf 'services:\n  web:\n    image: traefik/whoami:v1.10\n'
  if [ "${1:-}" = labelled ]; then
    printf '    deploy:\n      labels:\n        tierplan.ingress.host: %s\n        tierplan.ingress.port: "80"\n' "${APP_HOST}"
  fi
}

# ---------------------------------------------------------------------------------------
# Served checks and the restart window
# ---------------------------------------------------------------------------------------

# served_check HOST LABEL: the host answers 200 from here with the system roots (no
# verification switched off, and the address given with --resolve), and the issuer of the
# certificate it serves is Let's Encrypt production, not staging.
served_check() {
  local host="$1" label="$2" issuer
  served_200() {
    [ "$(curl -sS -o "${EVIDENCE}/served-${label}.html" -w '%{http_code}' --max-time 15 --resolve "${host}:443:${DIND_IP}" "https://${host}/" 2>/dev/null)" = 200 ]
  }
  poll 180 "https://${host}/ to answer 200 over the system roots" served_200 || die 1 "https://${host}/ did not answer 200 with a certificate the system roots verify"
  issuer="$(openssl s_client -connect "${DIND_IP}:443" -servername "${host}" </dev/null 2>/dev/null | openssl x509 -noout -issuer)"
  printf '%s\n' "${issuer}" >"${EVIDENCE}/issuer-${label}.txt"
  case "${issuer}" in
    *STAGING* | *Staging*) die 1 "${host} is served with a staging certificate: ${issuer}" ;;
    *"Let's Encrypt"*) ;;
    *) die 1 "${host} is not served with a Let's Encrypt certificate: ${issuer}" ;;
  esac
  step "${host} served: HTTP 200 over the system roots, ${issuer}"
}

# restart_window KIND: restarts TierPlan's task and measures how long the address stays dark.
# route probes TierPlan's own route (SELF_HOST); direct probes TierPlan's own port, for the rehearsal.
restart_window() {
  local kind="$1" url old probe_pid ready_pid ready_ms window parent="$$"
  local -a probe_args
  if [ "${kind}" = route ]; then
    probe_args=(--resolve "${SELF_HOST}:443:${DIND_IP}")
    url="https://${SELF_HOST}/"
  else
    probe_args=(--cacert "${EVIDENCE}/server.crt")
    url="${PUB}/healthz"
  fi
  : >"${EVIDENCE}/restart-probe.log"
  rm -f "${WORK}/ready.ms"
  old="$(tp_cid)"
  (
    trap - EXIT
    while kill -0 "${parent}" 2>/dev/null; do # the loop ends with the script even when nothing killed it
      code="$(curl -sS -o /dev/null -w '%{http_code}' --max-time 2 "${probe_args[@]}" "${url}" 2>/dev/null)" || true
      printf '%s %s\n' "$(date +%s%3N)" "${code:-000}" >>"${EVIDENCE}/restart-probe.log"
      sleep 0.2
    done
  ) &
  probe_pid=$!
  (
    trap - EXIT
    while kill -0 "${parent}" 2>/dev/null; do
      if docker exec "${RIG}" sh -c 'cid=$(docker ps -q --filter name=tierplan_tierplan --filter status=running | head -n 1); [ -n "$cid" ] && [ "$cid" != "$1" ] && docker exec "$cid" /usr/local/bin/tierplan healthcheck' sh "${old}" >/dev/null 2>&1; then
        date +%s%3N >"${WORK}/ready.ms"
        break
      fi
      sleep 0.2
    done
  ) &
  ready_pid=$!
  rig docker service update --force --detach=true "${TP_STACK}_tierplan" >/dev/null 2>&1 || die 1 "could not restart TierPlan"
  poll 120 "the new task to pass its own health check" test -s "${WORK}/ready.ms" || true
  ready_ms="$(cat "${WORK}/ready.ms" 2>/dev/null || true)"
  if [ -n "${ready_ms}" ]; then
    poll 120 "a 200 after readiness" awk -v r="${ready_ms}" '$1 >= r && $2 == 200 { f = 1 } END { exit !f }' "${EVIDENCE}/restart-probe.log" || true
  fi
  kill "${probe_pid}" "${ready_pid}" 2>/dev/null || true
  wait "${probe_pid}" "${ready_pid}" 2>/dev/null || true
  [ -n "${ready_ms}" ] || die 1 "the restarted TierPlan never passed its own health check"
  window="$(window_of "${EVIDENCE}/restart-probe.log" "${ready_ms}")" || die 1 "no 200 through ${url} followed the restart"
  printf 'window_ms=%s\n' "${window}" >"${EVIDENCE}/restart-window-${kind}.txt"
  [ "${kind}" != route ] || cp "${EVIDENCE}/restart-window-route.txt" "${EVIDENCE}/restart-window.txt"
  step "restart window (${kind}): window_ms=${window}"
  poll 120 "TierPlan after the restart" tp_healthy || die 1 "TierPlan did not turn healthy after the restart"
  poll 60 "TierPlan at ${PUB}" api_up || die 1 "TierPlan does not answer after the restart"
}

# ---------------------------------------------------------------------------------------
# rehearse: up to the first production order, no Cloudflare call
# ---------------------------------------------------------------------------------------
rehearse_tail() {
  # Registering a domain tests the Cloudflare token, so a labelled stack cannot be deployed
  # here: the refusal is the most this mode can prove about the labels.
  create_stack "${APP_STACK}" "$(app_compose labelled)"
  if deploy_stack; then
    die 1 "the labelled stack deployed with no domain registered"
  fi
  [ "${HTTP_CODE}" = 409 ] && [ "$(printf '%s' "${API_BODY}" | jq -r .type 2>/dev/null)" = ingress_refused ] \
    || die 1 "the labelled stack was not refused as ingress_refused (HTTP ${HTTP_CODE})"
  step "route of ${APP_HOST}: refused with no domain registered (ingress_refused); waiting_certificate is read in the run mode, after the domain is registered, because registering a domain calls Cloudflare"
  create_stack "${PLAIN_STACK}" "$(app_compose plain)"
  deploy_stack || die 1 "the unlabelled stack did not deploy"
  step "stack ${PLAIN_STACK} deployed through the API"
  if timeout 10 bash -c "exec 3<>/dev/tcp/${DIND_IP}/443" 2>/dev/null; then
    step "the proxy answers on ${DIND_IP}:443"
  else
    die 1 "nothing answers on ${DIND_IP}:443"
  fi
  restart_window direct
}

# ---------------------------------------------------------------------------------------
# run: the two production orders
# ---------------------------------------------------------------------------------------

# cert_state HOST: prints "<state> <failures> <staging>" of the certificate row of a hostname.
cert_state() {
  api GET "/api/env/${ENV_ID}/ingress/certificates"
  printf '%s' "${API_BODY}" | jq -r --arg h "$1" \
    '[.items[]? | select(.hostname == $h)][0] | if . == null then "none 0 false" else "\(.state) \(.consecutiveFailures // 0) \(.staging // false) \(if .lastError then "error" else "ok" end)" end' 2>/dev/null || echo "unknown 0 false ok"
}


# capture_failure LABEL: what a failed order leaves nowhere else, written before the hostname is withdrawn and the
# host is torn down (the teardown removes TierPlan's data and logs): the certificate rows, the budget, the ingress
# status and the tail of TierPlan's own log. The scan at the end of the run covers these files like all the others.
capture_failure() {
  local label="$1"
  api GET "/api/env/${ENV_ID}/ingress/certificates"
  printf '%s' "${API_BODY}" >"${EVIDENCE}/failure-${label}-certificates.json"
  api GET "/api/env/${ENV_ID}/ingress/certificates/budget"
  printf '%s' "${API_BODY}" >"${EVIDENCE}/failure-${label}-budget.json"
  api GET "/api/env/${ENV_ID}/ingress/status"
  printf '%s' "${API_BODY}" >"${EVIDENCE}/failure-${label}-status.json"
  rig docker service logs --no-task-ids --tail 600 "${TP_STACK}_tierplan" >"${EVIDENCE}/failure-${label}-tierplan.log" 2>&1 || true
  step "failure evidence kept: failure-${label}-certificates.json, -budget.json, -status.json, -tierplan.log"
}

# wait_certificate HOST WITHDRAW-FUNCTION: waits for the one order of a hostname. A failed
# order withdraws the hostname at once, so the issuance governor cannot try it again.
wait_certificate() {
  local host="$1" withdraw="$2" state failures staging flag last="" seen=0 start="${SECONDS}"
  while ((SECONDS - start < ORDER_DEADLINE)); do
    read -r state failures staging flag <<<"$(cert_state "${host}")"
    if attempt_failed "${state}" "${failures}" "${staging}" "${flag}" && [ "${failures}" != "${seen}" ]; then
      seen="${failures}"
      capture_failure "app-attempt${failures}"
      step "certificate of ${host}: attempt ${failures} failed; TierPlan retries it on its own schedule, waiting"
    fi
    if [ "${state} ${failures} ${staging} ${flag}" != "${last}" ]; then
      step "certificate of ${host}: ${state}"
      last="${state} ${failures} ${staging} ${flag}"
    fi
    if [ "${state}" = valid ]; then
      [ "${staging}" = false ] || die 1 "the certificate of ${host} is a staging one"
      return 0
    fi
    # A staging certificate is never served (it proves the DNS and stops), so a staging diagnosis ends its wait here.
    if [ "${ISSUER}" = staging ] && [ "${state}" = dns_proven_on_staging ]; then
      return 0
    fi
    if order_failed "${state}" "${failures}" "${staging}" "${flag}"; then
      capture_failure app
      "${withdraw}"
      step "order failed: ${host}"
      printf 'uat-https: the production order for %s failed; the hostname was withdrawn and not ordered again. Use a new UAT_PREFIX to run again.\n' "${host}" >&2
      exit 4
    fi
    sleep 1
  done
  capture_failure app
  "${withdraw}"
  step "order failed: ${host} (no certificate within the deadline)"
  exit 4
}

withdraw_app() {
  api GET "/api/env/${ENV_ID}/stacks"
  local id
  id="$(printf '%s' "${API_BODY}" | jq -r --arg n "${APP_STACK}" '[.items[]? | select(.name == $n)][0].id // empty')"
  [ -z "${id}" ] || api POST "/api/env/${ENV_ID}/stacks/${id}/remove" "$(jq -nc --arg n "${APP_STACK}" '{confirmName:$n,volumes:[],keepDefinition:false}')"
  step "withdrawn: ${APP_HOST} (its stack, and so its route label, removed; HTTP ${HTTP_CODE})"
}

withdraw_self() {
  api DELETE "/api/env/${ENV_ID}/ingress/self"
  step "withdrawn: ${SELF_HOST} (TierPlan's own route switched off; HTTP ${HTTP_CODE})"
}

register_domain() {
  local body
  body="$(jq -nc --arg s "${DOMAIN}" --arg i "${ISSUER}" --rawfile t "${CF_TOKEN_FILE}" '{suffix:$s,issuer:$i,token:($t | gsub("\\s"; ""))}')"
  api POST "/api/env/${ENV_ID}/ingress/domains" "${body}"
  body=""
  case "${HTTP_CODE}" in
    2??) ;;
    *) die 1 "registering ${DOMAIN} answered HTTP ${HTTP_CODE} $(printf '%s' "${API_BODY}" | jq -r '.type // empty' 2>/dev/null)" ;;
  esac
  printf '%s' "${API_BODY}" >"${EVIDENCE}/domain.json"
  step "domain ${DOMAIN} registered with the ${ISSUER} issuer"
  api_ok "accepting the certificate authority's terms" PUT /api/ingress/certificates/account '{"agreeTos":true}'
}

self_state() {
  api GET "/api/env/${ENV_ID}/ingress/status"
  printf '%s' "${API_BODY}" | jq -r '.selfRoute.state // empty' 2>/dev/null || true
}

run_tail() {
  local job state last="" i read_state flag failures staging
  register_domain

  # The labelled stack: its hostname's one production order.
  claim_order "${APP_HOST}"
  create_stack "${APP_STACK}" "$(app_compose labelled)"
  deploy_stack || die 1 "the labelled stack did not deploy (HTTP ${HTTP_CODE})"
  api GET "/api/env/${ENV_ID}/ingress/routes"
  state="$(printf '%s' "${API_BODY}" | jq -r --arg h "${APP_HOST}" '[.routes[]? | select(.hostname == $h)][0].state // "none"')"
  step "route of ${APP_HOST}: ${state}"
  wait_certificate "${APP_HOST}" withdraw_app
  if [ "${ISSUER}" = staging ]; then
    step "staging diagnosis: ${APP_HOST} proved its DNS on the staging issuer; a staging certificate is never served, so the served checks are skipped"
  else
    poll 180 "the route of ${APP_HOST} to serve" route_serving || die 1 "the route of ${APP_HOST} did not reach serving"
    api GET "/api/env/${ENV_ID}/ingress/routes"
    printf '%s' "${API_BODY}" >"${EVIDENCE}/routes-app.json"
    step "route of ${APP_HOST}: serving"
    served_check "${APP_HOST}" app
  fi

  # TierPlan's own route: the second and last order.
  claim_order "${SELF_HOST}"
  api_ok "switching TierPlan's own route on" POST "/api/env/${ENV_ID}/ingress/self" "$(jq -nc --arg h "${SELF_HOST}" '{hostname:$h}')"
  job="$(printf '%s' "${API_BODY}" | jq -r .jobId)"
  wait_job "/api/env/${ENV_ID}/ingress/jobs/${job}" "the own-route job" 120 || { withdraw_self; die 1 "the own-route job failed; the route was switched off and no order was made"; }
  step "own route on for ${SELF_HOST}: waiting for the tierplan-self lines"
  write_self_stack_file
  stack_deploy "${EVIDENCE}/tierplan-self.yml"
  step "stack redeployed with the tierplan-self lines"
  last=""
  state=""
  local seen=0 start="${SECONDS}"
  while ((SECONDS - start < ORDER_DEADLINE)); do
    if api_up; then
      read -r read_state failures staging flag <<<"$(cert_state "${SELF_HOST}")"
      if attempt_failed "${read_state}" "${failures}" "${staging}" "${flag}" && [ "${failures}" != "${seen}" ]; then
        seen="${failures}"
        capture_failure "self-attempt${failures}"
        step "certificate of ${SELF_HOST}: attempt ${failures} failed; TierPlan retries it on its own schedule, waiting"
      fi
      if order_failed "${read_state}" "${failures}" "${staging}" "${flag}"; then
        capture_failure self
        withdraw_self
        step "order failed: ${SELF_HOST}"
        printf 'uat-https: the production order for %s failed; its route was switched off and not ordered again. Use a new UAT_PREFIX to run again.\n' "${SELF_HOST}" >&2
        exit 4
      fi
      state="$(self_state)"
      if [ "${state}" != "${last}" ]; then
        step "own route state: ${state:-unknown}"
        last="${state}"
      fi
      [ "${state}" != serving ] || break
      if [ "${ISSUER}" = staging ] && [ "${read_state}" = dns_proven_on_staging ]; then
        capture_failure self-staging
        step "staging diagnosis: ${SELF_HOST} proved its DNS on the staging issuer; the own route is not served, so the window and the served checks are skipped"
        return 0
      fi
    fi
    sleep 1
  done
  if [ "${state:-}" != serving ]; then
    capture_failure self
    withdraw_self
    step "order failed: ${SELF_HOST} (the route did not serve within the deadline)"
    exit 4
  fi
  served_check "${SELF_HOST}" self
  grep -qi 'tierplan' "${EVIDENCE}/served-self.html" || die 1 "${SELF_HOST} did not answer with TierPlan's page"
  step "${SELF_HOST} answers with TierPlan's page"
  restart_window route
  if [ "${ISSUER}" = production ]; then
    step "Real certificates: ${APP_HOST} (labelled stack), ${SELF_HOST} (self route); Let's Encrypt production; one order each, never re-ordered by this run"
  else
    step "Staging diagnosis only, not the release UAT: ${APP_HOST}, ${SELF_HOST} on the staging issuer"
  fi
}

route_serving() {
  api GET "/api/env/${ENV_ID}/ingress/routes"
  [ "$(printf '%s' "${API_BODY}" | jq -r --arg h "${APP_HOST}" '[.routes[]? | select(.hostname == $h)][0].state // empty')" = serving ]
}

# ---------------------------------------------------------------------------------------
# Main
# ---------------------------------------------------------------------------------------
if [ "${mode}" = down ]; then
  step "down: tearing ${RIG} down"
  teardown
  exit 0
fi

: >"${EVIDENCE}/steps.txt"
step "uat-https ${mode} at ${SHA8}: ${APP_HOST}, ${SELF_HOST}"
rm -f "${EVIDENCE}/dev-swarm-before.txt" "${EVIDENCE}/dev-swarm-after.txt"
if [ "${mode}" = run ] && [ "${ISSUER}" = production ]; then
  # Refused before anything is built or any call is made: one production order per hostname, ever.
  ledger_ok "${LEDGER}" "${APP_HOST}" "${SELF_HOST}" || die 3 "a hostname already had its production order; nothing was built or ordered"
fi
need_tools
devswarm_list >"${EVIDENCE}/dev-swarm-before.txt" && BEFORE_TAKEN=1
if [ "${mode}" = run ]; then
  token_check
fi
build_images
rig_up
install_tierplan
add_swarm
enable_ingress
if [ "${mode}" = run ]; then
  run_tail
  if ! scan_names "${EVIDENCE}" "${CF_TOKEN_FILE}"; then
    die 5 "the evidence holds the token or a token-shaped name"
  fi
  step "evidence scan: no token-shaped file name, no file holds the token"
else
  rehearse_tail
  step "rehearse done: everything up to the first production order, no Cloudflare call"
fi
SUCCESS=1
