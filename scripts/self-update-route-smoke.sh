#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# SPDX-FileCopyrightText: 2026 The TierPlan Authors
#
# One update of TierPlan through the front door on a real engine, forward and back (SELF-03, SELF-04,
# SELF-05, SELF-08, SELF-09; D-10, D-13, D-39, D-56). An admin's session signs in, downloads the
# offered release from a registry, starts it with the password and finds the new version running; a
# second release, which dies after its migration, ends on the version and the data from just before.
# That one serves for ten seconds before it dies (the fault exit_ready), so that it has requests to
# refuse: a build that dies at start is never reached (scripts/self-update-smoke.sh runs that one).
# Nothing is played by the script: it only uses the API as a browser does, and looks.
#
# The engine is one privileged docker:29-dind container that this script starts and removes. In it,
# and only there:
#   - a registry answers as ghcr.io, by a line of the engine's hosts file and a certificate authority
#     of its own under certs.d. The images are builds of this tree, pushed to it and then removed,
#     so that the download has something to pull;
#   - the engine and its containers reach nothing outside it;
#   - the server takes its releases from /selfupdatetest/releases.json, which only a build with the
#     tag selfupdatetest reads (scripts/release-tags-check.sh).
# The server starts with the documented docker run command and that one more read-only mount.
#
# Run 1: v0.5.0 to v0.5.1. Run 2: v0.5.1 to v0.5.2, which ends. During each update one change and one
# read are sent every 250 milliseconds: no change may be accepted, and no read may get an answer other
# than 200 or none.
#
# One PASS or FAIL line per check, "PASS run 1: updated" and "PASS run 2: rolled back" only when every
# check of that run passed. NOTE lines tell what the engine did. The last line is "SELF-UPDATE ROUTE
# PASS", else "SELF-UPDATE ROUTE FAIL" and exit 1. No password, session or setup token is printed or
# put on a command line.
#
# Run it with `make self-update-route-smoke`, which builds the images. It needs Docker, curl, jq and
# openssl, python3 (to read a copy of the database) and the image registry:2, which is pulled when it
# is not there.
#
# Environment: OLD_IMAGE, GOOD_IMAGE and BAD_IMAGE (local tags of v0.5.0, v0.5.1 and v0.5.2, built
# with the tag selfupdatetest, the last with the fault "exit_ready"; required), TIERPLAN_CI_OWNER (the
# value of the engine's label), SELF_UPDATE_LOG_DIR (when set, the logs of a failed run are kept
# there), SELF_UPDATE_DOCKER (the docker command, for the script's tests).
set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/.."
# shellcheck source=scripts/self-update-lib.sh
. scripts/self-update-lib.sh

DOCKER="${SELF_UPDATE_DOCKER:-docker}"
OWNER="${TIERPLAN_CI_OWNER:-local-$$}"
LABEL="tierplan.ci.owner=${OWNER}"
IMAGE_VARIABLES=(OLD_IMAGE GOOD_IMAGE BAD_IMAGE)
ENGINE_IMAGE=docker:29-dind
REGISTRY_IMAGE=registry:2
REGISTRY_NAME=tp-registry
REGISTRY_NETWORK=tp-registry-net
REGISTRY_IP=172.29.0.2
REPOSITORY=ghcr.io/ianglennon/tierplan
OLD_VERSION=v0.5.0
GOOD_VERSION=v0.5.1
BAD_VERSION=v0.5.2

refuse() {
  echo "FAIL: $*"
  echo "SELF-UPDATE ROUTE FAIL"
  exit 1
}

# ---- what was asked for ----

for tool in "${DOCKER}" curl jq openssl python3; do
  command -v "${tool}" >/dev/null || refuse "${tool} is required"
done
for variable in "${IMAGE_VARIABLES[@]}"; do
  [ -n "${!variable:-}" ] || refuse "set ${variable}; run make self-update-route-smoke"
  "${DOCKER}" image inspect "${!variable}" >/dev/null 2>&1 || refuse "the image ${!variable} is not built; run make self-update-route-smoke"
done
"${DOCKER}" image inspect "${REGISTRY_IMAGE}" >/dev/null 2>&1 || "${DOCKER}" pull -q "${REGISTRY_IMAGE}" >/dev/null \
  || refuse "the image ${REGISTRY_IMAGE} could not be pulled"

# ---- clean-up ----

umask 077
WORK="$(mktemp -d)"

cleanup() {
  engine_remove
  rm -rf "${WORK}"
}
trap cleanup EXIT
trap 'exit 130' INT TERM

ADMIN_PW="$(openssl rand -hex 16)"
VALUE="value-$(openssl rand -hex 12)"

# ---- the engine and its registry ----

# The image ID and the registry's digest of each version, by its tag without the v.
declare -A ID DIGEST

# engine_put FILE writes standard input to FILE in the engine, whole or not at all, readable by all.
engine_put() {
  # shellcheck disable=SC2016
  eng_in sh -c 'set -e; cat >"$1.tmp"; chmod 644 "$1.tmp"; mv "$1.tmp" "$1"' sh "$1"
}

# cut_off keeps the engine and every container in it from opening a connection outside. The published
# port still answers.
cut_off() {
  eng iptables -I OUTPUT -o eth0 -m conntrack --ctstate NEW -j REJECT \
    && eng iptables -I DOCKER-USER -o eth0 -m conntrack --ctstate NEW -j REJECT
}

certificates() {
  local d="${WORK}/certs"
  mkdir -p "${d}"
  openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -days 2 -subj '/CN=self-update test CA' \
    -keyout "${d}/ca.key" -out "${d}/ca.crt" 2>/dev/null || return 1
  openssl req -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -subj '/CN=ghcr.io' \
    -keyout "${d}/registry.key" -out "${d}/registry.csr" 2>/dev/null || return 1
  printf 'subjectAltName=DNS:ghcr.io\nextendedKeyUsage=serverAuth\n' >"${d}/registry.ext"
  openssl x509 -req -in "${d}/registry.csr" -CA "${d}/ca.crt" -CAkey "${d}/ca.key" -CAcreateserial -days 2 \
    -extfile "${d}/registry.ext" -out "${d}/registry.crt" 2>/dev/null || return 1
  eng mkdir -p /certs /etc/docker/certs.d/ghcr.io /selfupdatetest || return 1
  eng chmod 755 /selfupdatetest || return 1
  engine_put /etc/docker/certs.d/ghcr.io/ca.crt <"${d}/ca.crt" || return 1
  engine_put /certs/registry.crt <"${d}/registry.crt" || return 1
  engine_put /certs/registry.key <"${d}/registry.key"
}

# publish VARIABLE VERSION pushes the image of VARIABLE to the registry as VERSION and removes it from
# the engine, which then has it from the registry only.
publish() {
  local image="${!1}" tag="${2#v}" out="" _
  edocker tag "${image}" "${REPOSITORY}:${tag}" || return 1
  ID[${tag}]="$(edocker image inspect -f '{{.Id}}' "${image}")" || return 1
  for _ in $(seq 1 30); do
    out="$(edocker push "${REPOSITORY}:${tag}" 2>&1)" && break
    out=""
    sleep 1
  done
  DIGEST[${tag}]="$(sed -n 's/.*digest: \(sha256:[0-9a-f]\{64\}\).*/\1/p' <<<"${out}" | tail -1)"
  [ -n "${DIGEST[${tag}]}" ] || return 1
  edocker rmi "${REPOSITORY}:${tag}" "${image}" >/dev/null || return 1
  ! edocker image inspect "${REPOSITORY}@${DIGEST[${tag}]}" >/dev/null 2>&1
}

engine_start() {
  ENGINE="tierplan-selfupdate-$$-route"
  ENGINE_KIND=29
  engine_run "${ENGINE_IMAGE}" || { bad "the throwaway engine could not be started"; return 1; }
  engine_wait || { bad "the throwaway engine's Docker did not answer within 90 seconds"; return 1; }
  read_port
  "${DOCKER}" save "${OLD_IMAGE}" "${GOOD_IMAGE}" "${BAD_IMAGE}" "${REGISTRY_IMAGE}" | eng_in docker load >/dev/null \
    || { bad "could not load the images into the engine"; return 1; }
  cut_off || { bad "the engine could not be cut off from outside"; return 1; }
  certificates || { bad "the registry's certificates could not be made"; return 1; }
  eng sh -c "echo '${REGISTRY_IP} ghcr.io' >>/etc/hosts" || { bad "the hosts line could not be written"; return 1; }
  # Before anything is pushed: the name must lead to the registry of the test and nowhere else.
  [[ "$(eng getent hosts ghcr.io)" == "${REGISTRY_IP} "* ]] || { bad "ghcr.io does not lead to the test's registry in the engine"; return 1; }
  edocker network create --subnet 172.29.0.0/24 "${REGISTRY_NETWORK}" >/dev/null || { bad "no network for the registry"; return 1; }
  edocker run -d --name "${REGISTRY_NAME}" --network "${REGISTRY_NETWORK}" --ip "${REGISTRY_IP}" -v /certs:/certs:ro \
    -e REGISTRY_HTTP_ADDR=0.0.0.0:443 -e REGISTRY_HTTP_TLS_CERTIFICATE=/certs/registry.crt \
    -e REGISTRY_HTTP_TLS_KEY=/certs/registry.key "${REGISTRY_IMAGE}" >/dev/null || { bad "the registry could not be started"; return 1; }
  publish OLD_IMAGE "${OLD_VERSION}" || { bad "${OLD_VERSION} could not be pushed to the registry"; return 1; }
  publish GOOD_IMAGE "${GOOD_VERSION}" || { bad "${GOOD_VERSION} could not be pushed to the registry"; return 1; }
  publish BAD_IMAGE "${BAD_VERSION}" || { bad "${BAD_VERSION} could not be pushed to the registry"; return 1; }
  pass "engine up ($(edocker version -f '{{.Server.Version}}')), cut off, with its registry"
  echo "NOTE: image store of the engine: $(edocker info -f '{{.Driver}} {{json .DriverStatus}}')"
}

# releases VERSION... writes the file of releases: the pushed digest of the server image of each
# VERSION, and made-up ones for the three other images, which nothing pulls.
releases() {
  local version tag list='{}' component
  for version in "$@"; do
    tag="${version#v}"
    list="$(jq -c --arg r "${REPOSITORY}" --arg t "${tag}" --arg d "${DIGEST[${tag}]}" '.[$r][$t] = $d' <<<"${list}")"
    for component in agent ingress keepalived; do
      list="$(jq -c --arg r "${REPOSITORY}-${component}" --arg t "${tag}" \
        --arg d "sha256:$(printf '%s %s' "${component}" "${tag}" | sha256sum | cut -d' ' -f1)" '.[$r][$t] = $d' <<<"${list}")"
    done
  done
  engine_put /selfupdatetest/releases.json <<<"${list}"
}

# The documented docker run command (docs/upgrade.md, "Upgrade with docker run") and one more
# read-only mount, of the test's releases.
start_server() {
  edocker run -d --name "${NAME}" --restart unless-stopped \
    -p 7480:7480 \
    -v "${VOLUME}:/data" \
    -v "${SOCKET}:${SOCKET}" \
    -v /proc/1/net/route:/host/route:ro \
    -v /selfupdatetest:/selfupdatetest:ro \
    "${REPOSITORY}:${OLD_VERSION#v}" >/dev/null
}

# ---- before the start ----

# offered VERSION asks for checks until VERSION is the release to move to. A check is started at most
# once a minute, so this can take longer than that.
offered() {
  local _
  for _ in $(seq 1 75); do
    api GET /api/settings/update-readiness
    [ "${CODE}" = 200 ] && [ "$(answer .target.version)" = "$1" ] && return 0
    api POST /api/settings/releases/check
    sleep 2
  done
  echo "  status ${CODE}, target $(answer '.target | tojson' | cut -c1-300), no target: $(answer .noTarget)"
  return 1
}

button_shows() {
  api GET /api/settings/self-update
  [ "${CODE}" = 200 ] && [ "$(answer .button)" = show ] && return 0
  echo "  status ${CODE}, button $(answer .button)"
  return 1
}

# readiness_lacks IDS: the checks that did not pass are IDS, a JSON array.
readiness_lacks() {
  api GET /api/settings/update-readiness
  [ "${CODE}" = 200 ] && [ "$(answer '[.checks[] | select(.state != "passed") | .id] | tojson')" = "$1" ] && return 0
  echo "  status ${CODE}, not passed: $(answer '[.checks[] | select(.state != "passed") | {id, state, reason, busy}] | tojson' | cut -c1-600)"
  return 1
}

DOWNLOAD_JOB=""

# downloads VERSION runs the download job to its end and tells what it showed on the way.
downloads() {
  local state="" phases="" seen="" line _
  api POST /api/settings/self-update/download
  [ "${CODE}" = 202 ] || { echo "  status ${CODE} $(answer '.type // .title')"; return 1; }
  DOWNLOAD_JOB="$(answer .jobId)"
  for _ in $(seq 1 3000); do
    api GET "/api/jobs/${DOWNLOAD_JOB}"
    state="$(answer .state)"
    line="$(answer '.items[0] | "\(.result.phase // "-") \(.current)/\(.total) \(.unit)"')"
    [[ " ${phases} " == *" ${line%% *} "* ]] || phases="${phases} ${line%% *}"
    [ "${state}" != running ] || [[ "${seen}" == *"[${line}]"* ]] || seen="${seen}[${line}]"
    [ "${state}" != running ] && break
    sleep 0.05
  done
  echo "NOTE: download of $1: state ${state}, phases seen:${phases}, item at the end: ${line} (state $(answer '.items[0].state'), code \"$(answer '.items[0].code')\"), layers $(answer '.items[0] | "\(.done)/\(.count)"')"
  echo "NOTE: progress seen while it ran: $(cut -c1-300 <<<"${seen:-none}")"
  [ "${state}" = done ]
}

# bytes_reached says whether the job's item ended with a progress in bytes.
bytes_reached() {
  api GET "/api/jobs/${DOWNLOAD_JOB}"
  [ "${CODE}" = 200 ] && jq -e '.items[0] | .unit == "bytes" and .total > 0' "${WORK}/api.out" >/dev/null
}

# what_the_pull_left VERSION tells the names the engine gives the pulled image.
what_the_pull_left() {
  echo "NOTE: after the pull of $1: $(edocker image inspect -f 'RepoDigests {{json .RepoDigests}} RepoTags {{json .RepoTags}} ID {{.Id}}' "${REPOSITORY}@${DIGEST[${1#v}]}" 2>&1 | head -1)"
}

CONFIRMATION=""

all_checks_pass() {
  readiness_lacks '[]' || return 1
  CONFIRMATION="$(answer .confirmation)"
  [ -n "${CONFIRMATION}" ]
}

# start_body PASSWORD: the body of the start, with the password taken from the environment of jq.
start_body() { P="$1" C="${CONFIRMATION}" jq -cn '{currentPassword: env.P, confirmation: env.C}'; }

wrong_password_is_refused() {
  local body
  body="$(start_body "wrong-$(openssl rand -hex 8)")"
  api POST /api/settings/self-update/start "${body}"
  [ "${CODE}" = 422 ] && grep -q current_password_incorrect "${WORK}/api.out" && return 0
  echo "  status ${CODE} $(answer '.type // .title')"
  return 1
}

# ---- the update ----

UPDATE_ID=""
UPDATE_JOB=""
OLD_CONTAINER=""
HELPER=""
RESULT=""

# start_update sends the start as the page does and takes what was there just before.
start_update() {
  local body running
  running="$(inspect "${NAME}")"
  OLD_CONTAINER="$(jq -r .Id <<<"${running}")"
  settings <<<"${running}" >"${WORK}/before.json" || return 1
  body="$(start_body "${ADMIN_PW}")"
  api POST /api/settings/self-update/start "${body}"
  [ "${CODE}" = 202 ] || { echo "  status ${CODE} $(answer '.type // .title') $(answer '.checks | tojson' | cut -c1-600)"; return 1; }
  UPDATE_ID="$(answer .updateId)"
  UPDATE_JOB="$(answer .jobId)"
  [ -n "${UPDATE_ID}" ] && [ "${UPDATE_ID}" != null ]
}

# follow_helper keeps the helper's log, from the moment its container is there.
follow_helper() {
  HELPER="tierplan-update-helper-${UPDATE_ID}"
  # shellcheck disable=SC2016
  "${DOCKER}" exec "${ENGINE}" sh -c 'i=0; until docker inspect "$1" >/dev/null 2>&1; do i=$((i+1)); [ $i -lt 600 ] || exit 0; sleep 0.1; done; exec docker logs -f "$1"' \
    sh "${HELPER}" >>"${WORK}/helper.log" 2>&1 </dev/null &
  FOLLOWER=$!
}

held() { grep -qi '^X-TierPlan-Updating:' "${WORK}/answer-headers" 2>/dev/null; }

# has_result says whether the update folder holds the result of THIS update.
has_result() { eng grep -qF "${UPDATE_ID}" "${FOLDER}/result.json" 2>/dev/null; }

REFUSED=0
ACCEPTED=0
AFTER_END=0

# watch_update RUN sends one change and one read every 250 milliseconds from the 202 until the server
# holds nothing any more, and counts the answers. The update is over at the first answer without the
# header of a held server, and the result of this update has to be there then.
watch_update() {
  local run="$1" deadline=$((SECONDS + 420)) n=0 body over="" type
  local unanswered=0 reads=0 unread=0 other="" badread="" early=0
  REFUSED=0
  ACCEPTED=0
  AFTER_END=0
  while [ "${SECONDS}" -lt "${deadline}" ] && [ -z "${over}" ]; do
    n=$((n + 1))
    body="{\"name\":\"during-${run}-${n}\",\"compose\":\"services:\\n  web:\\n    image: nginx:alpine\\n\"}"
    api POST "/api/env/${ENV_ID}/stacks" "${body}"
    case "${CODE}" in
      curl-failed | 000) unanswered=$((unanswered + 1)) ;;
      2??)
        if ! held && has_result; then
          AFTER_END=$((AFTER_END + 1))
        else
          ACCEPTED=$((ACCEPTED + 1))
        fi
        ;;
      *)
        type="$(answer .type)"
        if [ "${CODE}" = 503 ] && [[ "${type}" == *updating ]]; then
          REFUSED=$((REFUSED + 1))
        else
          [[ "${other}" == *" ${CODE}:${type}"* ]] || other="${other} ${CODE}:${type}"
        fi
        ;;
    esac
    api GET "/api/env/${ENV_ID}/stacks"
    case "${CODE}" in
      curl-failed | 000) unread=$((unread + 1)) ;;
      200)
        reads=$((reads + 1))
        if ! held; then
          if has_result; then over=yes; else early=$((early + 1)); fi
        fi
        ;;
      *) [[ "${badread}" == *" ${CODE}:"* ]] || badread="${badread} ${CODE}:$(answer .type)" ;;
    esac
    sleep 0.25
  done
  echo "NOTE: run ${run}: ${n} changes sent: ${REFUSED} answered 503 updating, ${unanswered} not answered, ${ACCEPTED} accepted while held, ${AFTER_END} after the end, other answers:${other:- none}"
  echo "NOTE: run ${run}: ${n} reads sent: ${reads} answered 200, ${unread} not answered, other answers:${badread:- none}"
  [ -n "${over}" ] || bad "the update did not end within 420 seconds"
  [ -z "${badread}" ] || bad "a read got an answer other than 200 or none" "${badread# }"
  [ "${early}" -eq 0 ] || bad "a read found nothing held before the update had a result" "${early} times"
}

# nothing_was_accepted RUN is the line of its own for the changes: none accepted, at least one refused
# as updating (else nothing was tried), and none of them there afterwards.
nothing_was_accepted() {
  local there
  api GET "/api/env/${ENV_ID}/stacks"
  there="$(answer "[.items[] | select(.name | startswith(\"during-$1-\"))] | length")"
  if [ "${ACCEPTED}" -eq 0 ] && [ "${REFUSED}" -gt 0 ] && [ "${CODE}" = 200 ] && [ "${there}" = "${AFTER_END}" ]; then
    echo "PASS run $1: no change was accepted during the update"
  else
    bad "run $1: no change was accepted during the update" "${ACCEPTED} accepted, ${REFUSED} refused as updating, ${there:-?} there for ${AFTER_END} made after the end"
  fi
}

# wait_helper_gone waits until the update's helper has removed itself, after which the result is the
# last word, and reads that.
wait_helper_gone() {
  local _ left=""
  for _ in $(seq 1 240); do
    left="$(edocker ps -a -q --filter "${HELPER_FILTER}")" && [ -z "${left}" ] && break
    sleep 1
  done
  stop_follower
  RESULT="$(eng cat "${FOLDER}/result.json")" || return 1
  [ -z "${left}" ]
}

# ---- after the end ----

result_is() {
  jq -e --arg u "${UPDATE_ID}" --arg o "$1" --arg r "$2" \
    '.updateId == $u and .outcome == $o and .by == "helper" and (.outcome == "updated" or ((.reason // "") | test($r)))' \
    <<<"${RESULT}" >/dev/null && return 0
  echo "  result $(jq -c '{outcome, by, step, reason}' <<<"${RESULT:-null}")"
  return 1
}

only_the_server() {
  [ "$(edocker ps -a --format '{{.Names}}' | grep -vx "${REGISTRY_NAME}")" = "${NAME}" ]
}

same_container() { [ "$(jq -r .Id <<<"$1")" = "${OLD_CONTAINER}" ]; }
other_container() { ! same_container "$1"; }
runs_the_image() { jq -e --arg id "$2" '.Image == $id' <<<"$1" >/dev/null; }
policy_kept() { jq -e '.HostConfig.RestartPolicy.Name == "unless-stopped"' <<<"$1" >/dev/null; }

# state_says OUTCOME FROM TO EXTRA: what the state route says of this update; EXTRA is one more jq
# condition on .last.
state_says() {
  api GET /api/settings/self-update
  [ "${CODE}" = 200 ] && jq -e --arg u "${UPDATE_ID}" --arg o "$1" --arg f "$2" --arg t "$3" \
    ".inProgress == null and (.last | .updateId == \$u and .outcome == \$o and .from == \$f and .to == \$t and ($4))" \
    "${WORK}/api.out" >/dev/null && return 0
  echo "  status ${CODE}, $(answer '{inProgress, last} | tojson' | cut -c1-600)"
  return 1
}

bell_says() {
  api GET /api/warnings
  [ "${CODE}" = 200 ] && jq -e --arg u "${UPDATE_ID}" --arg o "$1" \
    '[.items[] | select(.id == "update_outcome") | .update | select(.updateId == $u and .outcome == $o)] | length == 1' \
    "${WORK}/api.out" >/dev/null && return 0
  echo "  status ${CODE}, $(answer '[.items[] | {id, update}] | tojson' | cut -c1-600)"
  return 1
}

job_says() {
  api GET "/api/jobs/${UPDATE_JOB}"
  [ "${CODE}" = 200 ] && [ "$(answer .kind)" = self_update ] && [ "$(answer .state)" = "$1" ] && return 0
  echo "  status ${CODE}, $(answer '{kind, state, items: [.items[] | {state, code}]} | tojson' | cut -c1-600)"
  return 1
}

# audit_says ACTION TARGET: exactly one row of this action, and it is of the version TARGET.
audit_says() {
  api GET "/api/audit?action=$1&limit=10"
  [ "${CODE}" = 200 ] && jq -e --arg t "$2" '(.items | length) == 1 and .items[0].target == $t' "${WORK}/api.out" >/dev/null && return 0
  echo "  status ${CODE}, $(answer '[.items[] | {action, target, result, reason}] | tojson' | cut -c1-600)"
  return 1
}

has_environment() {
  api GET /api/environments
  [ "${CODE}" = 200 ] && jq -e --arg id "${ENV_ID}" 'any(.items[]; .id == $id)' "${WORK}/api.out" >/dev/null
}

changes_work_again() {
  api POST "/api/env/${ENV_ID}/stacks" "{\"name\":\"after-run-$1\",\"compose\":\"services:\\n  web:\\n    image: nginx:alpine\\n\"}"
  [ "${CODE}" = 201 ] && has_stack "after-run-$1"
}

the_snapshot_is_there() {
  # shellcheck disable=SC2016
  eng sh -c 'for f in "$1"/backups/preupdate-"$2"-*.db; do test -s "$f" && exit 0; done; exit 1' sh "${MOUNT}" "$1"
}

log_is_shown() {
  api GET /api/settings/self-update/log
  [ "${CODE}" = 200 ] && [ -n "$(answer .text)" ] && grep -q "database is at schema version ${FAULT_SCHEMA}" "${WORK}/api.out" && return 0
  echo "  status ${CODE} $(answer '.type // .title'), $(answer '.text | length') bytes of text"
  return 1
}

readiness_warns_of_rollback() {
  api GET /api/settings/update-readiness
  [ "${CODE}" = 200 ] && jq -e --arg v "$1" \
    '.target.version == $v and .target.rolledBack.at != null and (.target.rolledBack.reason | test("^(exited|restarted)$"))' \
    "${WORK}/api.out" >/dev/null && return 0
  echo "  status ${CODE}, target $(answer '.target | tojson' | cut -c1-600)"
  return 1
}

# dismiss OUTCOME dismisses this update's warning as the bell does: by the update and the outcome shown.
dismiss() {
  api POST /api/settings/self-update/dismiss "$(jq -cn --arg u "${UPDATE_ID}" --arg o "$1" '{updateId: $u, outcome: $o}')"
}

# A dismissal that names another outcome than the one the warning stands for takes nothing away.
wrong_dismissal_is_refused() {
  dismiss updated
  if [ "${CODE}" != 409 ] || [[ "$(answer .type)" != *update_outcome_changed ]]; then
    echo "  status ${CODE} $(answer '.type // .title')"
    return 1
  fi
  bell_says rolled_back
}

dismisses() {
  dismiss rolled_back
  [ "${CODE}" = 204 ] || { echo "  status ${CODE} $(answer '.type // .title')"; return 1; }
  api GET /api/warnings
  [ "${CODE}" = 200 ] && jq -e 'all(.items[]; .id != "update_outcome")' "${WORK}/api.out" >/dev/null
}

# still_signed_in asks with the cookie from before the update, which sign_in would replace.
still_signed_in() {
  api GET /api/me
  [ "${CODE}" = 200 ] && return 0
  echo "  status ${CODE} $(answer '.type // .title')"
  return 1
}

# the_fault_left_nothing stops the server and looks at its database: not the schema of the failed
# version, and nothing of its migration.
the_fault_left_nothing() {
  local now
  edocker stop -t 60 "${NAME}" >/dev/null || return 1
  now="$(database)" || return 1
  [ "${now%% *}" != "${FAULT_SCHEMA}" ] && [ "${now##* }" = 0 ] && return 0
  echo "  schema version and tables of the fault: ${now}"
  return 1
}

# end_checks VERSION IMAGE_TAG: what holds after either end.
end_checks() {
  local doc
  check "TierPlan holds no change any more" holds_no_more
  doc="$(inspect "${NAME}")"
  check "there is one TierPlan container and no helper" only_the_server
  check "it runs and was not restarted" runs_unrestarted "${doc}"
  check "it runs the image of $1" runs_the_image "${doc}" "${ID[${1#v}]}"
  check "it is $1" is_version "$1"
  check "the published port answers as $1" port_answers_as "$1"
  check "the restart policy is unless-stopped" policy_kept "${doc}"
  check "the settings and the port are those from before" same_settings "${NAME}"
  check "the same volume is at /data" data_mounted "${doc}"
  check "the admin's session from before the update is still signed in" still_signed_in
  check "the admin signs in again" sign_in
  check "the environment from before is there" has_environment
  check "the stack from before is there" has_stack kept-stack
  check "the job from before is there" has_job
}

begin_run() {
  SCENARIO="run $1"
  SCENARIO_FAILURES=0
  RESULT=""
  : >"${WORK}/helper.log"
  echo "=== run $1"
}

# to_the_start VERSION is everything from the check to the start: it returns 1 when it cannot go on.
to_the_start() {
  check "the check finds $1" offered "$1"
  check "the button's field says show" button_shows
  check "the readiness lacks only the image" readiness_lacks '["pulled"]'
  check "the download job ends done" downloads "$1"
  check "the job was told the progress in bytes" bytes_reached
  what_the_pull_left "$1"
  check "every readiness check passes, the pulled one too" all_checks_pass
  check "a wrong password is refused" wrong_password_is_refused
  start_update || { bad "the start was not accepted"; return 1; }
  pass "the start answered 202"
  follow_helper
}

first_run() {
  begin_run 1
  releases "${OLD_VERSION}" "${GOOD_VERSION}" || { bad "the file of releases could not be written"; return 1; }
  start_server || { bad "TierPlan ${OLD_VERSION} could not be started"; return 1; }
  server_up || { bad "TierPlan ${OLD_VERSION} did not answer within 120 seconds"; return 1; }
  set_up "${NAME}" || { bad "the first admin could not be made"; return 1; }
  make_rows || { bad "the environment, the stack and the job could not be made" "${ROWS_FAILED}"; return 1; }
  MOUNT="$(edocker volume inspect -f '{{.Mountpoint}}' "${VOLUME}")" || { bad "the data volume cannot be found"; return 1; }
  FOLDER="${MOUNT}/selfupdate"
  check "TierPlan says that it can be updated in one click" capable yes

  to_the_start "${GOOD_VERSION}" || return 1
  watch_update 1
  check "the helper removed itself" wait_helper_gone
  check "the result is updated" result_is updated ""
  nothing_was_accepted 1
  check "it is a new container" other_container "$(inspect "${NAME}")"
  end_checks "${GOOD_VERSION}"
  check "the state route says updated" state_says updated "${OLD_VERSION}" "${GOOD_VERSION}" '.reason == "" and .dataRestored == false'
  check "the snapshot file is there" the_snapshot_is_there "${OLD_VERSION}"
  check "the bell says updated" bell_says updated
  check "the job of the update is done" job_says done
  check "the audit log has update.completed for ${GOOD_VERSION}" audit_says update.completed "${GOOD_VERSION}"
  check "a change is accepted" changes_work_again 1
  SCENARIO_COMPLETE=yes
}

second_run() {
  local rows_before
  begin_run 2
  releases "${OLD_VERSION}" "${GOOD_VERSION}" "${BAD_VERSION}" || { bad "the file of releases could not be written"; return 1; }
  api POST "/api/env/${ENV_ID}/stacks" '{"name":"just-before","compose":"services:\n  web:\n    image: nginx:alpine\n"}'
  rows_before="${CODE}"
  check "a stack is made just before the start" test "${rows_before}" = 201

  to_the_start "${BAD_VERSION}" || return 1
  watch_update 2
  check "the helper removed itself" wait_helper_gone
  check "the result is rolled_back with exited or restarted" result_is rolled_back '^(exited|restarted)$'
  echo "NOTE: run 2: the reason is $(jq -r .reason <<<"${RESULT:-null}")"
  nothing_was_accepted 2
  check "it is the old container" same_container "$(inspect "${NAME}")"
  end_checks "${GOOD_VERSION}"
  check "the stack of just before is there" has_stack just-before
  check "the state route says rolled_back, with the data put back" state_says rolled_back "${GOOD_VERSION}" "${BAD_VERSION}" \
    '.dataRestored == true and .hasLog == true and (.reason | test("^(exited|restarted)$"))'
  check "the log route gives lines of the failed version, which had migrated" log_is_shown
  check "the readiness says that ${BAD_VERSION} was rolled back" readiness_warns_of_rollback "${BAD_VERSION}"
  check "the bell warns of the rollback" bell_says rolled_back
  check "a dismissal that names another outcome is refused, and the warning stays" wrong_dismissal_is_refused
  check "the warning is dismissed" dismisses
  check "the job of the update has failed" job_says failed
  check "the audit log has update.rolled_back for ${BAD_VERSION}" audit_says update.rolled_back "${BAD_VERSION}"
  check "a change is accepted" changes_work_again 2
  # Last, since it stops the server.
  check "the database has nothing of the failed version's migration" the_fault_left_nothing
  SCENARIO_COMPLETE=yes
}

# explain prints what there is to see of a failed run: names and states, no log.
explain() {
  echo "--- the containers (name, state)" >&2
  edocker ps -a --format '{{.Names}} {{.State}}: {{.Status}}' >&2 || true
  echo "--- the update's result and step" >&2
  jq -c '{outcome, by, step, reason}' <<<"${RESULT:-null}" >&2 || true
  { eng cat "${FOLDER}/journal.json" | jq -c '{step, reason}'; } >&2 2>/dev/null || true
  if [ -n "${SELF_UPDATE_LOG_DIR:-}" ]; then
    local dir="${SELF_UPDATE_LOG_DIR}/route-${SCENARIO// /-}"
    mkdir -p "${dir}"
    redact <"${WORK}/helper.log" >"${dir}/helper.log" || true
    edocker logs "${NAME}" 2>&1 | redact >"${dir}/server.log" || true
    eng cat "${FOLDER}/failed.log" 2>/dev/null | redact >"${dir}/failed.log" || true
    echo "--- logs kept in ${dir}" >&2
  fi
}

# one_run NAME END runs it and prints its line only when every check was made and passed.
one_run() {
  SCENARIO_COMPLETE=""
  "$1" || true
  if [ -n "${SCENARIO_COMPLETE}" ] && [ "${SCENARIO_FAILURES}" -eq 0 ]; then
    echo "PASS ${SCENARIO}: $2"
    SCENARIO=""
    return 0
  fi
  explain
  SCENARIO=""
  return 1
}

# ---- the run ----

host_lists >"${WORK}/host-before"

if engine_start; then
  # The second run starts where the first one ended.
  if one_run first_run updated; then
    one_run second_run "rolled back" || true
  fi
fi
engine_remove

ENGINE_KIND=""
host_lists >"${WORK}/host-after"
check "the host's containers, volumes and networks are as before" diff "${WORK}/host-before" "${WORK}/host-after"

if [ "${FAILURES}" -gt 0 ]; then
  echo "SELF-UPDATE ROUTE FAIL"
  exit 1
fi
echo "SELF-UPDATE ROUTE PASS"
