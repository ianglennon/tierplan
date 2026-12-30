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

# cut_off keeps the engine and every container in it from opening a connection outside. The published
# port still answers.
cut_off() {
  eng iptables -I OUTPUT -o eth0 -m conntrack --ctstate NEW -j REJECT \
    && eng iptables -I DOCKER-USER -o eth0 -m conntrack --ctstate NEW -j REJECT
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

# ---- after the end ----

only_the_server() {
  [ "$(edocker ps -a --format '{{.Names}}' | grep -vx "${REGISTRY_NAME}")" = "${NAME}" ]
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
