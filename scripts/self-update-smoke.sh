#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# SPDX-FileCopyrightText: 2026 The TierPlan Authors
#
# TierPlan's update of itself on real engines, the good ways and the bad ones (SELF-05, SELF-08;
# D-47, D-48, D-51, D-52, D-53, D-56). Each engine is one privileged docker:NN-dind container that
# this script starts and removes, so a mistake costs nothing: every call goes into that container.
# All images are builds of this tree, loaded with docker save and docker load; no registry is used.
#
# Each scenario begins with a fresh volume and an old server (v0.5.0) as a person might run it: two
# networks, one with a fixed address and an alias (and a chosen MAC address), a published port, a
# label and a variable of its own, a memory limit, a health setting of its own, on-failure:3, the
# socket and its group. The setup is finished over the API, and a stack and a job are made. Then the
# old server is stopped, the snapshot and the plan are written as a server writes them, and the
# helper is started:
#   - by the old server itself, which is started again, finds a plan with no helper and makes one
#     (good, schema, timeout, sick, slow), or
#   - by this script, when the helper's container has to carry the variable that makes a test build
#     stop after a step and wait to be killed (the *-killed-* scenarios).
#
# Scenarios:
#   good       v0.5.1 takes the server's place
#   schema     v0.5.1 applies one more migration and ends: rolled back, the data as before
#   timeout    v0.5.1 never says that it is ready, and the plan's limit is short: rolled back
#   sick       the health command of v0.5.1 fails once it is ready: rolled back
#   slow       v0.5.1 migrates for 100 seconds, while Docker calls it unhealthy: updated
#   helper-killed-S, engine-killed-S
#              the helper, or the whole engine, is killed after step S (stopped, renamed, created,
#              started on the way forward; new_removed, db_restored on the way back)
#
# One PASS or FAIL line per check, and "PASS scenario ENGINE SCENARIO" only when every check of a
# scenario passed. The last line is "SELF-UPDATE SMOKE PASS", else "SELF-UPDATE SMOKE FAIL" and
# exit 1. On a failure only names and states are printed. No password, setup token or variable's
# value is printed. The engines have the name tierplan-selfupdate-<pid>-<engine> and the label
# tierplan.ci.owner, publish on the loopback address only, and are removed with their volumes on
# exit; the host's containers, volumes and networks are compared before and after.
#
# Run it with `make self-update-smoke`, which builds the images. It needs Docker, curl, jq, openssl
# and python3 (to read a copy of the database).
#
# Environment: SELF_UPDATE_ENGINES (default "29"; 24 to 29 and 29-userns, which is Engine 29 with
# --userns-remap=default), SELF_UPDATE_SCENARIOS (default "good"; "all" for every one), OLD_IMAGE,
# NEW_IMAGE, NEW_IMAGE_SCHEMA, NEW_IMAGE_SLOW, NEW_IMAGE_TIMEOUT and NEW_IMAGE_SICK (local tags,
# required), TIERPLAN_CI_OWNER (the label's value), SELF_UPDATE_LOG_DIR (when set, the logs of a
# failed scenario are kept there), SELF_UPDATE_DOCKER (the docker command, for the script's tests),
# SELF_UPDATE_OLD_VERSION and SELF_UPDATE_NEW_VERSION (what the two images call themselves, default
# v0.5.0 and v0.5.1). OLD_IMAGE may be a published release: it needs no test build unless a scenario
# kills the helper or the engine.
set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/.."
# The engine, the requests and the comparisons, which the run through the start route uses too.
# shellcheck source=scripts/self-update-lib.sh
. scripts/self-update-lib.sh

DOCKER="${SELF_UPDATE_DOCKER:-docker}"
ENGINES="${SELF_UPDATE_ENGINES:-29}"
SCENARIOS="${SELF_UPDATE_SCENARIOS:-good}"
OWNER="${TIERPLAN_CI_OWNER:-local-$$}"
LABEL="tierplan.ci.owner=${OWNER}"
IMAGE_VARIABLES=(OLD_IMAGE NEW_IMAGE NEW_IMAGE_SCHEMA NEW_IMAGE_SLOW NEW_IMAGE_TIMEOUT NEW_IMAGE_SICK)
KNOWN_ENGINES="24 25 26 27 28 29 29-userns"
# The steps a helper or an engine is killed after.
CUT_STEPS="stopped renamed created started new_removed db_restored"

OLD_VERSION="${SELF_UPDATE_OLD_VERSION:-v0.5.0}"
NEW_VERSION="${SELF_UPDATE_NEW_VERSION:-v0.5.1}"
BACK=tp-back
FRONT_IP=172.30.0.10
# Not 02:42 and the address: Docker 24 derives that one, and the update rightly does not take it for chosen.
FRONT_MAC=02:aa:ac:1e:00:0a
SCENARIO_COMPLETE=""

# ---- the tally ----

scenario_begin() {
  ENGINE_KIND="$1"
  SCENARIO="$2"
  SCENARIO_FAILURES=0
  SCENARIO_COMPLETE=""
  echo "=== engine ${ENGINE_KIND}, scenario ${SCENARIO}"
}

# scenario_complete says that every check of the scenario was made.
scenario_complete() { SCENARIO_COMPLETE=yes; }

# scenario_end prints the one line that says the scenario passed: only when every check was made and
# none failed, so that a scenario that was cut short has no such line.
scenario_end() {
  if [ -n "${SCENARIO_COMPLETE}" ] && [ "${SCENARIO_FAILURES}" -eq 0 ]; then
    echo "PASS scenario ${ENGINE_KIND} ${SCENARIO}"
  fi
  SCENARIO=""
}

refuse() {
  echo "FAIL: $*"
  echo "SELF-UPDATE SMOKE FAIL"
  exit 1
}

all_scenarios() {
  local how step
  echo good schema timeout sick slow
  for how in helper engine; do
    for step in ${CUT_STEPS}; do echo "${how}-killed-${step}"; done
  done
}

engine_image() {
  case "$1" in
    29-userns) echo docker:29-dind ;;
    *) echo "docker:$1-dind" ;;
  esac
}

# ---- the engine ----

declare -A ID

engine_start() {
  local extra=()
  ENGINE="tierplan-selfupdate-$$-${ENGINE_KIND}"
  [ "${ENGINE_KIND}" != 29-userns ] || extra=(--userns-remap=default)
  engine_run "$(engine_image "${ENGINE_KIND}")" "${extra[@]}" \
    || { bad "the throwaway engine could not be started"; return 1; }
  engine_wait || { bad "the throwaway engine's Docker did not answer within 90 seconds"; return 1; }
  read_port
  engine_fill || return 1
  pass "engine up ($(edocker version -f '{{.Server.Version}}')), images loaded"
}

# engine_fill loads the images into the engine, and reads their IDs there and the group of the socket.
engine_fill() {
  local variable images=()
  for variable in "${IMAGE_VARIABLES[@]}"; do images+=("${!variable}"); done
  "${DOCKER}" save "${images[@]}" | eng_in docker load >/dev/null || { bad "could not load the images into the engine"; return 1; }
  for variable in "${IMAGE_VARIABLES[@]}"; do
    ID[${variable}]="$(edocker image inspect -f '{{.Id}}' "${!variable}")" || { bad "no image ID for ${variable}"; return 1; }
  done
  GID="$(eng stat -c %g "${SOCKET}")" || { bad "the socket's group cannot be read"; return 1; }
}

# ---- the old server ----

# A container that is left from an earlier scenario, its volume and its networks go first.
engine_reset() {
  local left
  stop_follower
  left="$(edocker ps -a -q)" || return 1
  # shellcheck disable=SC2086 # one ID per word
  [ -z "${left}" ] || edocker rm -f -v ${left} >/dev/null || return 1
  left="$(edocker volume ls -q)" || return 1
  # shellcheck disable=SC2086 # one name per word
  [ -z "${left}" ] || edocker volume rm -f ${left} >/dev/null || return 1
  edocker network rm "${FRONT}" "${BACK}" >/dev/null 2>&1 || true
}

# The server's own user namespace, on an engine that remaps them: there only the host's reaches the socket.
userns() { [ "${ENGINE_KIND}" != 29-userns ] || echo --userns=host; }

# The slow scenario's person has a short start period of their own: under the image's 35 minutes Docker never calls a
# migrating server unhealthy, which is what that scenario is about.
own_start_period() { [ "${SCENARIO}" != slow ] || echo --health-start-period=1s; }

start_old_server() {
  edocker network create --subnet 172.30.0.0/24 "${FRONT}" >/dev/null || return 1
  edocker network create --subnet 172.31.0.0/24 "${BACK}" >/dev/null || return 1
  # docker run with two networks, in the three calls that every engine takes.
  # shellcheck disable=SC2046 # userns and own_start_period are one flag or none
  edocker create --name "${NAME}" --restart on-failure:3 --memory 512m -p 7480:7480 -v "${VOLUME}:/data" \
    -v "${SOCKET}:${SOCKET}" --group-add "${GID}" $(userns) --label "${USER_LABEL}=${VALUE}" -e "SMOKE_VARIABLE=${VALUE}" \
    --health-interval 7s --health-retries 4 $(own_start_period) \
    --network "${FRONT}" --ip "${FRONT_IP}" --network-alias tierplan-front --mac-address "${FRONT_MAC}" \
    "${ID[OLD_IMAGE]}" >/dev/null || return 1
  edocker network connect --alias tierplan-back "${BACK}" "${NAME}" || return 1
  edocker start "${NAME}" >/dev/null
}

# ---- the update ----

UPDATE_ID=""
OLD_CONTAINER=""
HELPER=""
SCHEMA_BEFORE=""

# put FILE writes standard input into the update folder, as a server does: whole or not at all, 0600, of user 1000.
put() {
  # The variables are the engine's shell's.
  # shellcheck disable=SC2016
  eng_in sh -c 'set -e; umask 077; cat >"$1/.tmp"; chown 1000:1000 "$1/.tmp"; mv "$1/.tmp" "$1/$2"' sh "${FOLDER}" "$1"
}

# prepare NEW_VARIABLE READY_LIMIT stops the old server, takes the snapshot of its database and
# writes the plan of an update to the image of NEW_VARIABLE into ${WORK}/plan.json.
prepare() {
  local new="$1" limit="$2" running snapshot
  MOUNT="$(edocker volume inspect -f '{{.Mountpoint}}' "${VOLUME}")" || return 1
  FOLDER="${MOUNT}/selfupdate"
  UPDATE_ID="$(cat /proc/sys/kernel/random/uuid)"
  HELPER="tierplan-update-helper-${UPDATE_ID}"
  running="$(inspect "${NAME}")"
  OLD_CONTAINER="$(jq -r .Id <<<"${running}")"
  settings <<<"${running}" >"${WORK}/before.json" || return 1
  snapshot="preupdate-${OLD_VERSION}-$(date -u +%Y%m%dT%H%M%SZ).db"

  edocker stop -t 60 "${NAME}" >/dev/null || return 1
  # A server that stopped as it should has folded its write-ahead log into the database.
  eng test ! -s "${MOUNT}/tierplan.db-wal" || return 1
  SCHEMA_BEFORE="$(database)" || return 1
  # shellcheck disable=SC2016
  eng sh -c 'set -e; umask 077; mkdir -p "$1/backups" "$1/selfupdate"; cp "$1/tierplan.db" "$1/backups/$2"
    chown 1000:1000 "$1/backups" "$1/backups/$2" "$1/selfupdate"; chmod 700 "$1/backups" "$1/selfupdate"' \
    sh "${MOUNT}" "${snapshot}" || return 1

  jq -cn \
    --arg update "${UPDATE_ID}" --arg job "$(cat /proc/sys/kernel/random/uuid)" --arg now "$(date -u +%Y-%m-%dT%H:%M:%SZ)" \
    --arg old_version "${OLD_VERSION}" --arg old_image "${OLD_IMAGE}" --arg old_id "${ID[OLD_IMAGE]}" \
    --arg new_version "${NEW_VERSION}" --arg new_image "${!new}" --arg new_id "${ID[${new}]}" \
    --arg name "${NAME}" --arg socket "${SOCKET}" --arg snapshot "${snapshot}" --argjson limit "${limit}" --argjson running "${running}" \
    'def hex: "0123456789abcdef"[(. / 16 | floor):(. / 16 | floor) + 1] + "0123456789abcdef"[. % 16:. % 16 + 1];
    # As a server writes it (updates.ChosenMACs): an address that the engine derived from the IPv4 address is nobody'"'"'s choice.
    def chosen: (.MacAddress // "") as $mac | (.IPAddress // "") as $ip
      | if $ip != "" and $mac == (["02", "42"] + ($ip | split(".") | map(tonumber | hex)) | join(":")) then "" else $mac end;
    {v: 1, updateId: $update, createdAt: $now,
      from: {version: $old_version, image: $old_image, imageId: $old_id, digest: ""},
      to: {version: $new_version, image: $new_image, imageId: $new_id, digest: ""},
      server: {containerId: $running.Id, name: $name, restartPolicy: {name: "on-failure", maximumRetryCount: 3},
        stopTimeoutSeconds: 60, dataDir: "/data", socketPath: $socket,
        networks: [$running.NetworkSettings.Networks | to_entries[] | {name: .key, macAddress: (.value | chosen)}]},
      snapshot: $snapshot, databaseBytes: 0, readyLimitSeconds: $limit, soakSeconds: 30, jobId: $job,
      actor: {id: "smoke", name: "admin"}}' >"${WORK}/plan.json"
}

# start_by_server leaves a plan that the helper claimed and no helper, and starts the old server,
# which then makes the helper as the product makes it.
start_by_server() {
  local _
  put plan.json <"${WORK}/plan.json" || return 1
  jq -cn --arg update "${UPDATE_ID}" --arg now "$(date -u +%Y-%m-%dT%H:%M:%SZ)" \
    '{v: 1, updateId: $update, by: "helper", at: $now}' | put claim.json || return 1
  edocker start "${NAME}" >/dev/null || return 1
  for _ in $(seq 1 60); do
    if [ -n "$(edocker ps -a -q --filter "${HELPER_FILTER}")" ]; then
      follow_helper
      return 0
    fi
    # One that has done its part already is gone again.
    eng test -s "${FOLDER}/result.json" && return 0
    sleep 1
  done
  return 1
}

# before_helper is called when all is there that the helper needs and before it runs. The run with a real reboot
# has something to do here.
before_helper() { :; }

# start_by_script STOP starts the old server, writes the plan and makes the helper with the variable
# that has a test build stop, as launch.Spec makes it otherwise.
start_by_script() {
  edocker start "${NAME}" >/dev/null || return 1
  server_up || return 1
  put plan.json <"${WORK}/plan.json" || return 1
  # shellcheck disable=SC2046
  edocker create --name "${HELPER}" --user 1000:1000 --group-add "${GID}" $(userns) --network none --read-only \
    --cap-drop ALL --security-opt no-new-privileges --no-healthcheck --restart unless-stopped \
    --label tierplan.role=update-helper --label tierplan.keep=true \
    -e "DOCKER_HOST=unix://${SOCKET}" -e TIERPLAN_DATA_DIR=/data -e "TIERPLAN_UPDATE_ID=${UPDATE_ID}" -e "TIERPLAN_SELFUPDATE_TEST_STOP=$1" \
    -v "${SOCKET}:${SOCKET}" -v "${VOLUME}:/data" \
    "${ID[OLD_IMAGE]}" update-helper >/dev/null || return 1
  before_helper || return 1
  edocker start "${HELPER}" >/dev/null || return 1
  follow_helper
}

follow_helper() {
  stop_follower
  follow_log "${HELPER}" "${WORK}/helper.log"
}

has_result() { eng test -s "${FOLDER}/result.json"; }

# wait_stopped STEP waits until the helper says that it stopped after STEP. The way back has its result before the old
# server starts, so there a result is no early end.
wait_stopped() {
  local _
  for _ in $(seq 1 240); do
    # shellcheck disable=SC2016
    eng sh -c 'ls "$1"/.testfault-* >/dev/null 2>&1' sh "${FOLDER}" && return 0
    [[ "$1" == old_* ]] || ! has_result || return 1
    sleep 1
  done
  return 1
}

# kill_helper ends the helper's process from the engine's side, as a crash does.
kill_helper() {
  local pid
  pid="$(edocker inspect -f '{{.State.Pid}}' "${HELPER}")" || return 1
  [ "${pid}" -gt 0 ] || return 1
  eng kill -9 "${pid}"
}

# kill_engine kills the engine with everything in it, and starts it again.
kill_engine() {
  stop_follower
  "${DOCKER}" kill "${ENGINE}" >/dev/null || return 1
  "${DOCKER}" start "${ENGINE}" >/dev/null || return 1
  if ! engine_wait; then
    echo "--- the engine's own last lines" >&2
    "${DOCKER}" logs --tail 15 "${ENGINE}" 2>&1 | redact | cut -c1-300 >&2 || true
    return 1
  fi
  # Docker gives the engine another port on the host.
  read_port
}

UNHEALTHY_SEEN=""

# wait_result waits for result.json and then for the helper to be gone. Meanwhile it looks whether
# Docker calls the new server unhealthy.
wait_result() {
  local seconds="$1" _ new
  UNHEALTHY_SEEN=""
  for _ in $(seq 1 "${seconds}"); do
    has_result && break
    new="$(edocker inspect -f '{{.Image}} {{if .State.Health}}{{.State.Health.Status}}{{end}}' "${NAME}" 2>/dev/null || true)"
    [ "${new}" != "${ID[NEW_IMAGE_SLOW]} unhealthy" ] || UNHEALTHY_SEEN=yes
    sleep 1
  done
  has_result || return 1
  # The helper watches the old server too after a rollback, for up to 3 minutes, and then removes itself.
  for _ in $(seq 1 240); do
    [ -z "$(edocker ps -a -q --filter "${HELPER_FILTER}")" ] && break
    sleep 1
  done
  RESULT="$(eng cat "${FOLDER}/result.json")"
}

RESULT=""

# explain prints what there is to see of a failed scenario: names and states, no log.
explain() {
  echo "--- the containers (name, state)" >&2
  edocker ps -a --format '{{.Names}} {{.State}}: {{.Status}}' >&2 || true
  echo "--- the update's result and step" >&2
  jq -c '{outcome, by, step, reason}' <<<"${RESULT:-null}" >&2 || true
  { eng cat "${FOLDER}/journal.json" | jq -c '{step, reason}'; } >&2 2>/dev/null || true
  if [ -n "${SELF_UPDATE_LOG_DIR:-}" ]; then
    local dir="${SELF_UPDATE_LOG_DIR}/${ENGINE_KIND}-${SCENARIO}"
    mkdir -p "${dir}"
    redact <"${WORK}/helper.log" >"${dir}/helper.log" || true
    edocker logs "${NAME}" 2>&1 | redact >"${dir}/server.log" || true
    eng cat "${FOLDER}/failed.log" 2>/dev/null | redact >"${dir}/failed.log" || true
    redact <"${WORK}/before.json" >"${dir}/settings-before.json" 2>/dev/null || true
    redact <"${WORK}/after.json" >"${dir}/settings-after.json" 2>/dev/null || true
    echo "--- logs kept in ${dir}" >&2
  fi
}

result_is() {
  jq -e --arg u "${UPDATE_ID}" --arg o "$1" --arg r "$2" \
    '.updateId == $u and .outcome == $o and .by == "helper" and (.outcome == "updated" or ((.reason // "") | test($r)))' \
    <<<"${RESULT}" >/dev/null
}

only_the_server() { [ "$(edocker ps -a --format '{{.Names}}')" = "${NAME}" ]; }

runs_the_image() { jq -e --arg id "$2" '.Image == $id' <<<"$1" >/dev/null; }

same_container() { [ "$(jq -r .Id <<<"$1")" = "${OLD_CONTAINER}" ]; }

other_container() { ! same_container "$1"; }

policy_kept() { jq -e '.HostConfig.RestartPolicy == {Name: "on-failure", MaximumRetryCount: 3}' <<<"$1" >/dev/null; }

state_says() {
  api GET /api/settings/self-update
  [ "${CODE}" = 200 ] && jq -e --arg u "${UPDATE_ID}" --arg o "$1" --arg f "${OLD_VERSION}" --arg t "${NEW_VERSION}" \
    '.last.updateId == $u and .last.outcome == $o and .last.from == $f and .last.to == $t' "${WORK}/api.out" >/dev/null
}

# the_failed_server_migrated: the log that was saved of the failed server says that it applied the
# migration, without which the putting back of the data would have nothing to prove.
the_failed_server_migrated() { eng grep -q "database is at schema version ${FAULT_SCHEMA}" "${FOLDER}/failed.log"; }

# check_end OUTCOME NEW_VARIABLE: what holds after an update to the image of NEW_VARIABLE that ended as OUTCOME.
check_end() {
  local outcome="$1" new="$2"
  local doc
  doc="$(inspect "${NAME}")"
  check "the one container is ${NAME}: no second one and no helper" only_the_server
  check "it runs and was not restarted" runs_unrestarted "${doc}"
  if [ "${outcome}" = updated ]; then
    check "it is a new container" other_container "${doc}"
    check "it runs the new image" runs_the_image "${doc}" "${ID[${new}]}"
    check "it is ${NEW_VERSION}" is_version "${NEW_VERSION}"
  else
    check "it is the old container" same_container "${doc}"
    check "it runs the old image" runs_the_image "${doc}" "${ID[OLD_IMAGE]}"
    check "it is ${OLD_VERSION}" is_version "${OLD_VERSION}"
  fi
  check "the restart policy is on-failure:3" policy_kept "${doc}"
  check "the settings are those from before" same_settings "${NAME}"
  check "the same volume is at /data" data_mounted "${doc}"
  local version="${NEW_VERSION}"
  [ "${outcome}" = updated ] || version="${OLD_VERSION}"
  check "the published port answers as ${version}" port_answers_as "${version}"
  check "TierPlan holds no change any more" holds_no_more
  check "the admin signs in" sign_in
  check "the state route says ${outcome}" state_says "${outcome}"
  check "the stack from before is there" has_stack kept-stack
  check "the job from before is there" has_job
  check "a change is accepted" accepts_a_change
}

# scenario_body runs one scenario. It returns when it cannot go on, with a FAIL line written.
scenario_body() {
  local how="" step="" new=NEW_IMAGE limit=180 wait=300 outcome=updated reason="" stop
  case "${SCENARIO}" in
    good) ;;
    schema) new=NEW_IMAGE_SCHEMA outcome=rolled_back reason='^(restarted|exited)$' ;;
    timeout) new=NEW_IMAGE_TIMEOUT limit=30 outcome=rolled_back reason='^ready_timeout$' ;;
    sick) new=NEW_IMAGE_SICK outcome=rolled_back reason='^unhealthy$' ;;
    slow) new=NEW_IMAGE_SLOW wait=420 ;;
    *-killed-*)
      how="${SCENARIO%%-killed-*}" step="${SCENARIO#*-killed-}"
      case "${step}" in
        new_removed | db_restored) new=NEW_IMAGE_SCHEMA outcome=rolled_back reason='^(restarted|exited)$' ;;
      esac
      ;;
  esac

  engine_reset || { bad "the engine could not be emptied"; return 1; }
  : >"${WORK}/helper.log"
  RESULT=""
  FOLDER=""
  start_old_server || { bad "TierPlan ${OLD_VERSION} could not be started"; return 1; }
  server_up || { bad "TierPlan ${OLD_VERSION} did not answer within 120 seconds"; return 1; }
  set_up "${NAME}" || { bad "the setup could not be completed"; return 1; }
  make_rows || { bad "the stack and the job could not be made" "${ROWS_FAILED}"; return 1; }
  check "TierPlan says that it can be updated in one click" capable yes
  prepare "${new}" "${limit}" || { bad "the snapshot and the plan could not be made"; return 1; }

  if [ -z "${how}" ]; then
    start_by_server || { bad "the old server made no update helper"; return 1; }
  else
    stop="${step}"
    # The third change of this step is the removal of the new container, after its policy and its stop.
    [ "${step}" != new_removed ] || stop=new_removed:3
    start_by_script "${stop}" || { bad "the helper could not be started"; return 1; }
    wait_stopped "${step}" || { bad "the helper did not stop after the step ${step}"; return 1; }
    case "${how}" in
      helper) kill_helper || { bad "the helper could not be killed"; return 1; } ;;
      engine)
        kill_engine || { bad "the engine could not be killed and started again"; return 1; }
        ;;
    esac
    pass "the ${how} was killed after the step ${step}"
    [ -z "$(edocker ps -a -q --filter "${HELPER_FILTER}")" ] || follow_helper
  fi

  wait_result "${wait}" || { bad "there is no result.json within ${wait} seconds"; return 1; }
  check "the result is ${outcome}${reason:+ with a reason of ${reason}}" result_is "${outcome}" "${reason}"

  check_end "${outcome}" "${new}"

  case "${SCENARIO}" in
    schema | *-killed-new_removed | *-killed-db_restored)
      check "the failed server had applied its migration" the_failed_server_migrated
      ;;
    slow) check "Docker said unhealthy while the new server migrated" test -n "${UNHEALTHY_SEEN}" ;;
  esac
  # Last, since it stops the server.
  if [ "${SCENARIO}" = slow ]; then
    check "the database has the new schema" database_is "${FAULT_SCHEMA} 1"
  else
    check "the database has the schema from before and nothing of the fault" database_is "${SCHEMA_BEFORE}"
  fi
  scenario_complete
}

# On an engine that remaps users, a server that was run as usual cannot read the socket. It then
# does not know what its install is, so it must not offer the update, and an update must not start,
# so that nothing fails half-way.
refuses_to_start() {
  local body
  body="$(P="${ADMIN_PW}" jq -cn '{currentPassword: env.P, confirmation: "0.5.1"}')"
  api POST /api/settings/self-update/start "${body}"
  [ "${CODE}" = 409 ] && [[ "$(answer .type)" == *shape_unsupported ]] && return 0
  echo "  status ${CODE} $(answer '.type // .title')"
  return 1
}

check_remapped_refusal() {
  engine_reset || { bad "the engine could not be emptied"; return 1; }
  edocker run -d --name "${NAME}" -p 7480:7480 -v "${VOLUME}:/data" -v "${SOCKET}:${SOCKET}" \
    --group-add "${GID}" "${ID[OLD_IMAGE]}" >/dev/null || { bad "the server could not be started without --userns=host"; return 1; }
  server_up && set_up "${NAME}" || { bad "the setup without --userns=host could not be completed"; return 1; }
  check "without --userns=host TierPlan cannot tell whether it can be updated in one click" capable unknown
  check "without --userns=host an update is refused before anything changes" refuses_to_start
  check "without --userns=host there is still the one server" only_the_server
}

# The script's own tests and scripts/self-update-reboot.sh read the functions above and stop here.
if [ "${SELF_UPDATE_LIB:-}" = yes ]; then
  return 0
fi

# ---- what was asked for ----

[ "${SCENARIOS}" != all ] || SCENARIOS="$(all_scenarios | tr '\n' ' ')"
for engine in ${ENGINES}; do
  [[ " ${KNOWN_ENGINES} " == *" ${engine} "* ]] || refuse "there is no engine \"${engine}\"; SELF_UPDATE_ENGINES takes ${KNOWN_ENGINES}"
done
for scenario in ${SCENARIOS}; do
  [[ " $(all_scenarios | tr '\n' ' ') " == *" ${scenario} "* ]] || refuse "there is no scenario \"${scenario}\""
done
[ -n "${ENGINES// /}" ] && [ -n "${SCENARIOS// /}" ] || refuse "no engine or no scenario was asked for"
for tool in "${DOCKER}" curl jq openssl python3; do
  command -v "${tool}" >/dev/null || refuse "${tool} is required"
done
for variable in "${IMAGE_VARIABLES[@]}"; do
  [ -n "${!variable:-}" ] || refuse "set ${variable}; run make self-update-smoke"
  "${DOCKER}" image inspect "${!variable}" >/dev/null 2>&1 || refuse "the image ${!variable} is not built; run make self-update-smoke"
done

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

# ---- the run ----

host_lists >"${WORK}/host-before"

for engine in ${ENGINES}; do
  ENGINE_KIND="${engine}"
  SCENARIO=""
  echo "=== engine ${engine}"
  if engine_start; then
    [ "${engine}" != 29-userns ] || check_remapped_refusal || true
    for scenario in ${SCENARIOS}; do
      scenario_begin "${engine}" "${scenario}"
      scenario_body || true
      [ "${SCENARIO_FAILURES}" -eq 0 ] && [ -n "${SCENARIO_COMPLETE}" ] || explain
      scenario_end
    done
  fi
  engine_remove
done

ENGINE_KIND=""
host_lists >"${WORK}/host-after"
check "the host's containers, volumes and networks are as before" diff "${WORK}/host-before" "${WORK}/host-after"

if [ "${FAILURES}" -gt 0 ]; then
  echo "SELF-UPDATE SMOKE FAIL"
  exit 1
fi
echo "SELF-UPDATE SMOKE PASS"
