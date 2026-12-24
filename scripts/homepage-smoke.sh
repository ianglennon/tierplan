#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# SPDX-FileCopyrightText: 2026 The TierPlan Authors
#
# Runs the widget of docs/homepage.md in a real Homepage against a real TierPlan and
# reads the numbers off the rendered page (plan 45-09, DOC-09, D-28 to D-31). A schema
# check cannot see that Homepage turns a null into NaN, or that a later Homepage renames
# an option; only the rendered page can.
#
# What it does, each step with a PASS or FAIL line:
#
#   - starts TierPlan (the image `make e2e-image` builds, tierplan:e2e) on a private
#     Docker network with its HTTPS port published on 127.0.0.1 at a port Docker
#     chooses, completes setup and makes a read-only token over all environments
#   - takes the yaml block that follows the marker `homepage-smoke: widget` in
#     docs/homepage.md and changes only the host (https://tierplan.example.com becomes
#     TierPlan's name on the private network); the group, the service, the labels and
#     the fields are read from the block, not typed here
#   - starts Homepage (a GPL-3.0 image that is only run here: it is in no Dockerfile,
#     no goreleaser entry and no released file) with the token as a file read through
#     HOMEPAGE_FILE_, the way the page recommends
#   - state 1, an install with no environments: Homepage's own proxy route for the
#     widget answers the four values that TierPlan's API answers to the same token, and
#     a real browser (e2e/homepage/render.mjs) shows 0, 0, 0 and 0
#   - state 2, one agent environment that never connected: the same two checks give 1
#     and three dashes (an unknown count is a dash, a real zero is 0, D-24)
#   - the token is revoked: TierPlan answers 401, and the tile shows the error the
#     page's table names, with no number
#
# TLS is on and nothing skips a check: the script trusts the certificate it copies out of
# TierPlan's data volume (curl --cacert). Homepage v2.10.0 checks no certificate at all,
# which docs/homepage.md says in plain words; nothing here relies on a setting.
#
# Secrets (the setup token, the password, the session cookie, the CSRF token and the API
# token) live in files of a 0600 work directory that is removed on every exit path. They
# reach curl through files (-H @file, -d @file), never as an argument, and nothing prints
# them: a failure prints codes, labels and tile texts, and a container's log tail only
# after every line that holds a secret is dropped (TierPlan logs its setup token at start).
#
# Concurrency (CI runners share hosts): every container, network and volume carries a run
# id in its name, the label tierplan.ci.owner=$TIERPLAN_CI_OWNER (local-<pid> when unset,
# so `make ci-clean` removes what a killed run left) and the label
# tierplan.homepage-smoke.run=<run id>, which is what this script's own cleanup removes by:
# only its own resources, and nothing of another run. Homepage's host port is picked free
# before `docker create` because HOMEPAGE_ALLOWED_HOSTS has to hold it when Homepage
# starts; TierPlan's port is Docker's choice. A port taken in between makes `docker start`
# fail and the run end with FAIL: nothing is tried again.
#
# Environment: IMAGE (default tierplan:e2e). Needs Docker, curl, jq and Node, and the
# Chromium of e2e/ (`make homepage-smoke` installs both). The Homepage image is pinned in
# one place, the HOMEPAGE_IMAGE line below.
# Prints one PASS or FAIL line per check, the time the run took, and exits 1 if any check
# failed.
set -euo pipefail
umask 077

# The Homepage image, by version and digest (D-28). To try another version: pull it, put its
# tag and index digest here, make docs/homepage.md name the same version (TestDocsHomepageVersion
# fails until it does), then run `make homepage-smoke`.
HOMEPAGE_IMAGE='ghcr.io/gethomepage/homepage:v2.10.0@sha256:4bc3722255a9265326a963ec0897fd4281a3431f7506e0b4f72dd51187f2242f'

cd "$(dirname "$0")/.."
IMAGE="${IMAGE:-tierplan:e2e}"
GUIDE="docs/homepage.md"
STARTED="${SECONDS}"

for tool in docker curl jq node; do
  command -v "${tool}" >/dev/null || { echo "FAIL: ${tool} is required" >&2; exit 1; }
done
docker image inspect "${IMAGE}" >/dev/null 2>&1 || { echo "FAIL: the image ${IMAGE} is not built; run make e2e-image" >&2; exit 1; }

RUN_ID="$$-$(od -An -N3 -tx1 /dev/urandom | tr -d ' \n')"
OWNER_LABEL="tierplan.ci.owner=${TIERPLAN_CI_OWNER:-local-$$}"
RUN_LABEL="tierplan.homepage-smoke.run=${RUN_ID}"
PREFIX="tierplan-homepage-smoke-${RUN_ID}"
NET="${PREFIX}-net"
VOL="${PREFIX}-data"
TP="${PREFIX}-tp"
HP="${PREFIX}-hp"
WORK="$(mktemp -d)"
SEC="${WORK}/sec"
mkdir -p "${SEC}"
FAILS=0

# Removes this run's resources and nothing else: its containers by the run label, then its
# network and volume by name. Runs on every exit path, including an interrupt.
cleanup() {
  local rc=$? ids
  trap - EXIT INT TERM HUP
  ids="$(docker ps -aq --filter "label=${RUN_LABEL}" 2>/dev/null || true)"
  # shellcheck disable=SC2086
  [ -z "${ids}" ] || docker rm -f -v ${ids} >/dev/null 2>&1 || true
  docker network rm "${NET}" >/dev/null 2>&1 || true
  docker volume rm -f "${VOL}" >/dev/null 2>&1 || true
  rm -rf "${WORK}"
  exit "${rc}"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
trap 'exit 129' HUP

pass() { echo "PASS: $*"; }
fail() { echo "FAIL: $*"; FAILS=$((FAILS + 1)); }
die() { echo "FAIL: $*"; exit 1; }

# keep_secret FILE: remembers the contents of FILE (a secret) so that a log tail can be
# stripped of every line that holds it. Empty lines are never kept: one would match all.
keep_secret() { grep -v '^$' "$1" >>"${SEC}/values" || true; }
# safe_tail CONTAINER: the last lines of a container's log, without a line that holds a
# secret. TierPlan logs the setup token once, at its first start, before this script knows it:
# until a secret is known only the warning and error lines are shown, and never a line that
# names the setup.
safe_tail() {
  if [ -s "${SEC}/values" ]; then
    docker logs "$1" 2>&1 | tail -n 30 | grep -vFf "${SEC}/values" || true
  else
    docker logs "$1" 2>&1 | grep -E '"level":"(WARN|ERROR)"' | grep -vi 'setup' | tail -n 15 || true
  fi
}

# wait_url URL WANT SECONDS: waits until URL answers the status WANT, bounded by a
# deadline (not a count of tries). Prints the last status it saw on failure.
wait_url() {
  local url="$1" want="$2" end=$((SECONDS + $3)) code=""
  while :; do
    code="$(curl -sS -o /dev/null -w '%{http_code}' --max-time 3 "${url}" 2>/dev/null || true)"
    [ "${code}" = "${want}" ] && return 0
    [ "${SECONDS}" -ge "${end}" ] && { echo "last status ${code}"; return 1; }
    sleep 0.5
  done
}

# ---- the widget of the page ----------------------------------------------------------------

SRC_HOST='https://tierplan.example.com'
TP_URL="https://${TP}:7480"

markers="$(grep -c '^<!-- homepage-smoke: widget -->$' "${GUIDE}" || true)"
[ "${markers}" = 1 ] || die "${GUIDE} has ${markers} homepage-smoke markers, want exactly 1"
# The yaml block that follows the marker directly (only blank lines between them).
awk '
  /^<!-- homepage-smoke: widget -->$/ { seen = 1; next }
  seen && !open && /^```yaml$/ { open = 1; next }
  seen && open && /^```$/ { exit }
  seen && open { print; next }
  seen && /[^[:space:]]/ { exit }
' "${GUIDE}" >"${SEC}/widget.orig.yaml"
[ -s "${SEC}/widget.orig.yaml" ] || die "${GUIDE} has no yaml block directly after the homepage-smoke marker"
replaced="$(grep -cF "${SRC_HOST}" "${SEC}/widget.orig.yaml" || true)"
[ "${replaced}" -ge 1 ] || die "the widget of ${GUIDE} does not name ${SRC_HOST}, so there is no host to change"
orig="$(cat "${SEC}/widget.orig.yaml")"
printf '%s\n' "${orig//"${SRC_HOST}"/${TP_URL}}" >"${SEC}/services.yaml"
if grep -qi 'example\.com' "${SEC}/services.yaml"; then
  die "the widget still names example.com after the host was changed"
fi

GROUP="$(sed -n '1s/^- \(.*\):$/\1/p' "${SEC}/services.yaml")"
SERVICE="$(sed -n 's/^    - \(.*\):$/\1/p' "${SEC}/services.yaml" | head -n 1)"
[ -n "${GROUP}" ] && [ -n "${SERVICE}" ] || die "the widget has no group and service name in the shape of the page"
LABELS_JSON="$(sed -n 's/^ *label: *//p' "${SEC}/services.yaml" | jq -R -s -c 'split("\n")[:-1]')"
mapfile -t FIELDS < <(sed -n 's/^ *- field: *//p' "${SEC}/services.yaml")
[ "${#FIELDS[@]}" -eq "$(jq 'length' <<<"${LABELS_JSON}")" ] && [ "${#FIELDS[@]}" -gt 0 ] || die "the widget's fields and labels do not pair up"
for f in "${FIELDS[@]}"; do
  [[ "${f}" =~ ^[A-Za-z0-9_]+(\.[A-Za-z0-9_]+)*$ ]] || die "the widget has a field that is not a dotted name: ${f}"
done
FIELDS_EXPR="[$(printf '.%s,' "${FIELDS[@]}" | sed 's/,$//')]"
mapfile -t TOKEN_VARS < <(grep -o '{{HOMEPAGE_FILE_[A-Z0-9_]*}}' "${SEC}/services.yaml" | sort -u | sed 's/^{{//; s/}}$//')
[ "${#TOKEN_VARS[@]}" -eq 1 ] || die "the widget should read its token from exactly one HOMEPAGE_FILE_ variable, found ${#TOKEN_VARS[@]}"
TOKEN_VAR="${TOKEN_VARS[0]}"
# What the page's table says a revoked token shows: the first backticked sentence of its 401 row.
WANT_DETAIL="$(grep -m1 '^| API Error, and Information shows `[^`]*` .*| 401 ' "${GUIDE}" | sed 's/^[^`]*`\([^`]*\)`.*/\1/')"
[ -n "${WANT_DETAIL}" ] || die "${GUIDE} has no troubleshooting row for a 401 to check the revoked token against"
pass "the widget of ${GUIDE} (group ${GROUP}, service ${SERVICE}, ${#FIELDS[@]} fields) with only its host changed to ${TP_URL}"

# ---- TierPlan ---------------------------------------------------------------------------

docker network create --label "${OWNER_LABEL}" --label "${RUN_LABEL}" "${NET}" >/dev/null
docker volume create --label "${OWNER_LABEL}" --label "${RUN_LABEL}" "${VOL}" >/dev/null
docker run -d --name "${TP}" --network "${NET}" --label "${OWNER_LABEL}" --label "${RUN_LABEL}" \
  -v "${VOL}:/data" -p 127.0.0.1::7480 -e TIERPLAN_RELEASE_CHECK=off \
  --health-interval 2s --health-start-period 0s --health-retries 10 "${IMAGE}" >/dev/null

tp_ready() {
  local end=$((SECONDS + 90)) state=""
  while :; do
    state="$(docker inspect -f '{{if .State.Health}}{{.State.Health.Status}}{{else}}none{{end}}' "${TP}")"
    [ "${state}" = healthy ] && return 0
    [ "$(docker inspect -f '{{.State.Running}}' "${TP}")" = true ] || break
    [ "${SECONDS}" -ge "${end}" ] && break
    sleep 0.5
  done
  echo "TierPlan's health is '${state}'"
  return 1
}
tp_ready || { safe_tail "${TP}" >&2; die "TierPlan did not become healthy"; }
TP_PORT="$(docker port "${TP}" 7480/tcp | head -n 1 | sed 's/.*://')"
PUBLIC="https://localhost:${TP_PORT}"
docker cp "${TP}:/data/tls/server.crt" "${WORK}/server.crt" >/dev/null
pass "TierPlan is healthy at ${PUBLIC} on a private network"

# tp_curl PATH ARGS...: the published port, the certificate checked against the copy taken
# from TierPlan's own data volume.
tp_curl() {
  local path="$1"
  shift
  curl -sS --cacert "${WORK}/server.crt" --max-time 20 "$@" "${PUBLIC}${path}"
}
# problem OUTFILE: the type of the JSON problem in a response body, never the body itself.
problem() { jq -r '.type // "no problem document"' "$1" 2>/dev/null || echo "no JSON body"; }
# admin_curl METHOD PATH [BODYFILE]: a signed-in, state-changing call; prints the status and
# leaves the body in ${SEC}/out.
admin_curl() {
  local method="$1" path="$2" body="${3:-}" args=()
  [ -z "${body}" ] || args=(-H 'Content-Type: application/json' -d "@${body}")
  tp_curl "${path}" -X "${method}" -o "${SEC}/out" -w '%{http_code}' \
    -H "Origin: ${PUBLIC}" -H "@${SEC}/hdr-csrf" -H "@${SEC}/hdr-cookie" ${args[@]+"${args[@]}"} || true
}

docker exec "${TP}" /usr/local/bin/tierplan setup-token >"${SEC}/setup"
keep_secret "${SEC}/setup"
od -An -N16 -tx1 /dev/urandom | tr -d ' \n' >"${SEC}/pw"
keep_secret "${SEC}/pw"
jq -n --rawfile t "${SEC}/setup" --rawfile pw "${SEC}/pw" --arg url "${PUBLIC}" \
  '{token: ($t | rtrimstr("\n")), username: "admin", password: $pw, instanceName: "Homepage smoke", publicUrl: $url}' >"${SEC}/setup.json"
code="$(tp_curl /api/setup/complete -o "${SEC}/complete.json" -D "${SEC}/complete.hdr" -w '%{http_code}' \
  -H 'Content-Type: application/json' -d "@${SEC}/setup.json" || true)"
[ "${code}" = 200 ] || { safe_tail "${TP}" >&2; die "setup answered ${code} (${PUBLIC}): $(problem "${SEC}/complete.json")"; }
# The cookie's name depends on the public URL, so the whole name=value pair is kept.
COOKIE="$(grep -i '^set-cookie:' "${SEC}/complete.hdr" | head -n 1 | tr -d '\r' | sed 's/^[^:]*: *//; s/;.*//')"
CSRF="$(jq -r '.csrfToken // empty' "${SEC}/complete.json")"
[ -n "${COOKIE}" ] && [ -n "${CSRF}" ] || die "setup gave no session cookie or no CSRF token"
printf 'Cookie: %s\n' "${COOKIE}" >"${SEC}/hdr-cookie"
printf 'X-CSRF-Token: %s\n' "${CSRF}" >"${SEC}/hdr-csrf"
printf '%s\n%s\n%s\n' "${COOKIE}" "${COOKIE#*=}" "${CSRF}" >>"${SEC}/values"
unset COOKIE CSRF

# A read-only token over all environments, expiring in a day (the page recommends a year;
# nothing here lives that long).
jq -n --arg e "$(date -u -d '+1 day' +%FT%TZ)" '{name: "homepage-smoke", mode: "read", envScope: "all", expiresAt: $e}' >"${SEC}/mint.json"
code="$(admin_curl POST /api/me/tokens "${SEC}/mint.json")"
[ "${code}" = 201 ] || die "making the API token answered ${code}: $(problem "${SEC}/out")"
jq -j '.secret' "${SEC}/out" >"${SEC}/token"
jq -r '.token.id' "${SEC}/out" >"${SEC}/token-id"
TOKEN_MODE="$(jq -r '.token.mode' "${SEC}/out")"
[ -s "${SEC}/token" ] && [ "${TOKEN_MODE}" = read ] || die "the API token is not a read-only one (mode '${TOKEN_MODE}')"
keep_secret "${SEC}/token"
printf 'Authorization: Bearer ' >"${SEC}/hdr-auth"
cat "${SEC}/token" >>"${SEC}/hdr-auth"
pass "setup completed and a read-only token for all environments was made"

# direct_values: the four fields as TierPlan's API answers them to the token; prints the
# status on the first line when it is not 200, else a JSON array.
direct_values() {
  local c
  c="$(tp_curl /api/fleet/summary -H "@${SEC}/hdr-auth" -o "${SEC}/summary.json" -w '%{http_code}' || true)"
  if [ "${c}" != 200 ]; then
    echo "status ${c}"
    return 0
  fi
  jq -c "${FIELDS_EXPR}" "${SEC}/summary.json" 2>/dev/null || echo "unreadable"
}

# ---- Homepage ---------------------------------------------------------------------------

docker image inspect "${HOMEPAGE_IMAGE}" >/dev/null 2>&1 || docker pull "${HOMEPAGE_IMAGE}" >/dev/null \
  || die "the Homepage image ${HOMEPAGE_IMAGE} is not here and could not be pulled"

HP_PORT="$(node -e 'const s = require("net").createServer(); s.listen(0, "127.0.0.1", () => { console.log(s.address().port); s.close(); });')"
HP_URL="http://localhost:${HP_PORT}"
HP_VERSION="${HOMEPAGE_IMAGE#*:}"
HP_VERSION="${HP_VERSION%%@*}"
mkdir -p "${WORK}/hp/conf" "${WORK}/hp/secrets"
cp "${SEC}/services.yaml" "${WORK}/hp/conf/services.yaml"
printf 'disableUpdateCheck: true\n' >"${WORK}/hp/conf/settings.yaml"
cp "${SEC}/token" "${WORK}/hp/secrets/tierplan_token"
# docker create, docker cp and docker start leave nothing on the host owned by root (a bind
# mount would: Homepage writes its logs next to its configuration). The container has no
# Docker socket, no host mount and no port beyond 127.0.0.1.
docker create --name "${HP}" --network "${NET}" --label "${OWNER_LABEL}" --label "${RUN_LABEL}" \
  -p "127.0.0.1:${HP_PORT}:3000" \
  -e "HOMEPAGE_ALLOWED_HOSTS=localhost:${HP_PORT}" \
  -e "${TOKEN_VAR}=/run/secrets/tierplan_token" \
  "${HOMEPAGE_IMAGE}" >/dev/null
docker cp "${WORK}/hp/conf" "${HP}:/app/config" >/dev/null
docker cp "${WORK}/hp/secrets" "${HP}:/run/secrets" >/dev/null
docker start "${HP}" >/dev/null
last="$(wait_url "${HP_URL}/api/healthcheck" 200 90)" || { safe_tail "${HP}" >&2; die "Homepage's health check never answered 200 (${last})"; }
pass "Homepage ${HP_VERSION} is up, with the token read from a file through ${TOKEN_VAR}"

GROUP_ENC="$(jq -rn --arg s "${GROUP}" '$s | @uri')"
SERVICE_ENC="$(jq -rn --arg s "${SERVICE}" '$s | @uri')"
# proxy_route: Homepage's own route for the widget; prints the status and leaves the body in
# ${SEC}/proxy.json.
proxy_route() {
  curl -sS --max-time 30 -o "${SEC}/proxy.json" -w '%{http_code}' \
    "${HP_URL}/api/services/proxy?type=customapi&group=${GROUP_ENC}&service=${SERVICE_ENC}" || true
}
# render MODE: the browser part; leaves its output in ${SEC}/render.json and its complaint
# (labels and tile texts only) in ${SEC}/render.err. Returns its status.
render() {
  node e2e/homepage/render.mjs "${HP_URL}" "${SERVICE}" "${LABELS_JSON}" "$1" >"${SEC}/render.json" 2>"${SEC}/render.err"
}

# check_state NAME WANT_API WANT_TEXT: both product states are checked the same way.
check_state() {
  local name="$1" want_api="$2" want_text="$3" got code seen
  got="$(direct_values)"
  if [ "${got}" = "${want_api}" ]; then
    pass "${name}: TierPlan's API answers ${got} to the token"
  else
    fail "${name}: TierPlan's API answered ${got} to the token, want ${want_api}"
  fi
  code="$(proxy_route)"
  seen="$(jq -c "${FIELDS_EXPR}" "${SEC}/proxy.json" 2>/dev/null || echo "no summary in the answer")"
  if [ "${code}" = 200 ] && [ "${seen}" = "${got}" ]; then
    pass "${name}: Homepage's proxy route for the widget answers 200 with the same four values ${seen}"
  else
    fail "${name}: Homepage's proxy route answered ${code} with ${seen}, want 200 with ${got} (the API's answer)"
  fi
  if render values; then
    seen="$(jq -r --argjson l "${LABELS_JSON}" '[$l[] as $k | .[$k]] | join(" ")' "${SEC}/render.json")"
    if [ "${seen}" = "${want_text}" ]; then
      pass "${name}: the page shows '${want_text}' under the labels ${LABELS_JSON}"
    else
      fail "${name}: the page shows '${seen}' under the labels ${LABELS_JSON}, want '${want_text}'"
    fi
  else
    sed 's/^/  /' "${SEC}/render.err"
    fail "${name}: the page could not be read"
  fi
}

check_state "no environments" '[0,0,0,0]' '0 0 0 0'

# ---- the second state: one agent environment that never connected ------------------------

printf '%s\n' '{"kind":"agent","name":"never-connected"}' >"${SEC}/env.json"
code="$(admin_curl POST /api/environments "${SEC}/env.json")"
[ "${code}" = 201 ] || die "adding the agent environment answered ${code}: $(problem "${SEC}/out")"
end=$((SECONDS + 60))
until [ "$(tp_curl /api/fleet/summary -H "@${SEC}/hdr-auth" | jq -r '.environments.needAttention // empty' 2>/dev/null || true)" = 1 ]; do
  [ "${SECONDS}" -lt "${end}" ] || die "the summary never showed one environment needing attention"
  sleep 0.5
done
check_state "an agent environment that never connected" '[1,null,null,null]' '1 - - -'

# ---- a revoked token ---------------------------------------------------------------------

code="$(admin_curl DELETE "/api/me/tokens/$(cat "${SEC}/token-id")")"
case "${code}" in
  2??) pass "the token was revoked (${code})" ;;
  *) die "revoking the token answered ${code}: $(problem "${SEC}/out")" ;;
esac
got="$(direct_values)"
if [ "${got}" = "status 401" ]; then
  pass "revoked: TierPlan answers 401 to the token"
else
  fail "revoked: TierPlan answered '${got}' to the token, want status 401"
fi
code="$(proxy_route)"
if [ "${code}" = 401 ]; then
  pass "revoked: Homepage's proxy route answers 401 as TierPlan does"
else
  fail "revoked: Homepage's proxy route answered ${code}, want 401"
fi
if render error; then
  tile="$(jq -r '.tile' "${SEC}/render.json")"
  blocks="$(jq -r '.blocks' "${SEC}/render.json")"
  if [ "${blocks}" = 0 ] && grep -qF 'API Error' <<<"${tile}" && jq -r '.info' "${SEC}/render.json" | grep -qF -- "${WANT_DETAIL}"; then
    pass "revoked: the tile says API Error with no number, and Information shows '${WANT_DETAIL}', as the page's table says"
  else
    fail "revoked: the tile shows '${tile}' with ${blocks} values, want API Error, no values and '${WANT_DETAIL}' behind Information"
  fi
else
  sed 's/^/  /' "${SEC}/render.err"
  fail "revoked: the page could not be read"
fi

echo "homepage-smoke: took $((SECONDS - STARTED)) s"
if [ "${FAILS}" -ne 0 ]; then
  echo "FAIL: ${FAILS} homepage smoke check(s) failed"
  exit 1
fi
echo "HOMEPAGE SMOKE OK"
