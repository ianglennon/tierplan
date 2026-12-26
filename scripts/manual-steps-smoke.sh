#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# SPDX-FileCopyrightText: 2026 The TierPlan Authors
#
# The manual steps of Settings > About, run by a shell on a real engine (SELF-01, SELF-02; D-10 to
# D-13, D-38, D-44, D-53), with a build that is older than the published release, so that there is
# a real offer. The engine is one privileged docker:29-dind container that this script starts and
# removes, so a mistake costs nothing.
#
# Part 1, docker run: TierPlan with a restart policy, a published port, a volume, the socket, a
# second network and two variables of its own. Every command comes from GET /api/settings/install
# and is run in the page's order: the backup through a terminal, as a person types it, the pull, the
# incomplete run command (which has to start nothing), stop, restart_off, rename, the completed run
# command, connect and logs. Then the engine is restarted, and then the way back that the page
# describes is walked.
#
# Part 2, compose: a file in a folder whose name has a space, in which TierPlan depends on another
# service whose configuration has changed since it was started. The printed steps, then the way back.
#
# The only changes to a printed command, and the functions that make them, are under "the changes
# to a printed command" below:
#
#   1. with_next: the pinned image reference is exchanged for the local build. The database of this
#      build has migrations that the published release does not know, so the release would refuse to
#      start on it. That is the downgrade rule and no fault of the command. A person does not do
#      this. The pinned reference itself is pulled as printed and started once, with the argument
#      version, and no install runs on it.
#   2. complete_run: in the docker run command the values are typed into its SET_ variables and the
#      line with COMPLETE_THIS_COMMAND is deleted, which is what the command asks a person to do.
#
# Two things a person has no step for are stood in for. The new build changes no database, so no
# snapshot is written: a copy of the database, made while TierPlan is stopped, stands in for one. The
# way back lists and restores it with the two commands of docs/upgrade.md, "Rolling back", which are
# read from that page: only the container's name and the snapshot's are put into them. And the old
# image of the compose walk is a local one, so compose pull is not run for it.
#
# One PASS or FAIL line per check, "MANUAL STEPS SMOKE PASS" at the end, else "MANUAL STEPS SMOKE
# FAIL" and exit 1. The engine has the name tierplan-steps-<pid> and the label tierplan.ci.owner,
# publishes on the loopback address only, and is removed with its volumes on exit. No passphrase,
# password, setup token or variable's value is printed.
#
# Run it with `make manual-steps-smoke`, which builds the image as v0.3.0. It needs Docker with
# buildx, curl, jq, openssl and python3, and the engine needs to reach the hosts of the release
# check, and Docker Hub for the alpine of "Rolling back". It is not part of CI.
#
# Environment (all optional): IMAGE (default tierplan:e2e), TIERPLAN_CI_OWNER (the label's value),
# MANUAL_STEPS_DOCKER (the docker command; a test hook for scripts/test-scripts.sh).
set -euo pipefail

cd "$(dirname "$0")/.."

IMAGE="${IMAGE:-tierplan:e2e}"
OWNER="${TIERPLAN_CI_OWNER:-local-$$}"
LABEL="tierplan.ci.owner=${OWNER}"
ENGINE="tierplan-steps-$$"
ENGINE_IMAGE=docker:29-dind
# The tags are this run's own, so that a second run on the host does not lose its images when the
# first ends.
BASE_TAG="tierplan-steps:v0.3.0-$$"
NEXT_TAG="tierplan-steps:next-$$"
OTHER_TAG="tierplan-steps:other-$$" # the image of the other service of the compose file
SOCKET=/var/run/docker.sock
NAME=tierplan
NETWORK=steps-net
VOLUME=tierplan-data
# The name TierPlan's own certificate always has. curl connects it to the engine's published port.
PUBLIC=https://localhost:7480
ON_ENGINE=/root/steps
COMPOSE_DIR="/root/steps compose"
BACKUP_FILE=tierplan-backup.tierplan
# The words of the page, for the way back.
PAGE_WORDS=web/src/i18n/en/settings.json
# The guide, for the commands that put a snapshot back.
GUIDE=docs/upgrade.md

docker() {
  if [ -n "${MANUAL_STEPS_DOCKER:-}" ]; then
    "${MANUAL_STEPS_DOCKER}" "$@"
  else
    command docker "$@"
  fi
}

refuse() {
  echo "FAIL: $*"
  echo "MANUAL STEPS SMOKE FAIL: $*" >&2
  exit 1
}

for tool in curl jq openssl python3 awk sed; do
  command -v "${tool}" >/dev/null || refuse "${tool} is required"
done
docker image inspect "${IMAGE}" >/dev/null 2>&1 \
  || refuse "the image ${IMAGE} is not built; run make manual-steps-smoke"

# documented TEXT prints the command of the guide's "Rolling back" that holds the text, on one line.
documented() {
  awk '/^## / { sec = ($0 == "## Rolling back") }
    sec && /^ *```/ { code = !code; next }
    sec && code { sub(/^ +/, ""); if (sub(/ *\\$/, "")) { line = line $0 " "; next } print line $0; line = "" }' "${GUIDE}" \
    | grep -F -- "$1"
}
LIST_SNAPSHOTS="$(documented 'ls -l /data/backups')" || refuse "${GUIDE} has no command that lists the snapshots"
RESTORE_SNAPSHOT="$(documented 'cp /data/backups/SNAPSHOT ')" || refuse "${GUIDE} has no command that restores a snapshot"

umask 077
WORK="$(mktemp -d)"
FAILURES=0
PORT=""

pass() { echo "PASS: $*"; }
bad() {
  echo "FAIL: $1${2:+ ($2)}"
  FAILURES=$((FAILURES + 1))
}
# holds is jq -e without its output, for check: a redirect on check would swallow its PASS line.
holds() { jq -e "$@" >/dev/null; }
# check NAME COMMAND...: PASS when the command succeeds.
check() {
  local name="$1"
  shift
  if "$@"; then pass "${name}"; else bad "${name}"; fi
}

cleanup() {
  docker rm -f -v "${ENGINE}" >/dev/null 2>&1 || true
  docker rmi "${NEXT_TAG}" "${BASE_TAG}" "${OTHER_TAG}" >/dev/null 2>&1 || true
  rm -rf "${WORK}"
}
trap cleanup EXIT
trap 'exit 130' INT TERM

ADMIN_PW="$(openssl rand -hex 16)"
BACKUP_PW="$(openssl rand -hex 16)"
CANARY="canary-$(openssl rand -hex 12)"
OTHER_VALUE="value-$(openssl rand -hex 12)"

# redact hides what was made above in anything that is printed.
redact() {
  sed -e "s/${CANARY}/<canary>/g" -e "s/${OTHER_VALUE}/<value>/g" \
    -e "s/${BACKUP_PW}/<passphrase>/g" -e "s/${ADMIN_PW}/<password>/g"
}

# ---- the engine ----

eng() { docker exec "${ENGINE}" "$@" </dev/null; }
eng_in() { docker exec -i "${ENGINE}" "$@"; } # for a command that reads standard input
edocker() { eng docker "$@"; }

# engine_up waits for the engine's Docker and reads the port it publishes, which a restart changes.
engine_up() {
  local _
  for _ in $(seq 1 90); do
    if edocker info >/dev/null 2>&1; then
      PORT="$(docker port "${ENGINE}" 7480/tcp | sed -n '1s/.*://p')"
      return 0
    fi
    sleep 1
  done
  return 1
}

# ---- the images ----

# The three carry the label. NEXT_TAG stands in for the release that a step names and differs from
# the build that runs first in one label, so that the check sees which of the two a container runs.
printf 'FROM %s\n' "${IMAGE}" \
  | docker buildx build --builder default --load -q --label "${LABEL}" -t "${BASE_TAG}" - >/dev/null \
  || refuse "could not tag ${IMAGE} as ${BASE_TAG}"
printf 'FROM %s\n' "${BASE_TAG}" \
  | docker buildx build --builder default --load -q --label tierplan.steps=next -t "${NEXT_TAG}" - >/dev/null \
  || refuse "could not make ${NEXT_TAG}"
docker tag "${BASE_TAG}" "${OTHER_TAG}" || refuse "could not make ${OTHER_TAG}"
RUNNING="$(docker run --rm --label "${LABEL}" "${BASE_TAG}" version | awk '{print $1}')"
[[ "${RUNNING}" =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]] \
  || refuse "${IMAGE} is not a release build (${RUNNING}); run make manual-steps-smoke"

docker run -d --privileged --name "${ENGINE}" --hostname steps-engine --label "${LABEL}" \
  -e DOCKER_TLS_CERTDIR= -p 127.0.0.1::7480 "${ENGINE_IMAGE}" >/dev/null \
  || refuse "the throwaway engine could not be started"
engine_up || refuse "the throwaway engine's Docker did not answer within 90 seconds"
docker save "${BASE_TAG}" "${NEXT_TAG}" "${OTHER_TAG}" | eng_in docker load >/dev/null \
  || refuse "could not load the images into the engine"
BASE_ID="$(edocker image inspect -f '{{.Id}}' "${BASE_TAG}")"
NEXT_ID="$(edocker image inspect -f '{{.Id}}' "${NEXT_TAG}")"
[ "${BASE_ID}" != "${NEXT_ID}" ] || refuse "the two local images are the same"
eng mkdir -p "${ON_ENGINE}" "${COMPOSE_DIR}"
pass "engine up, images loaded (build ${RUNNING})"

# ---- the server ----

# cid WHAT: the container of the server. WHAT is a container's name, or compose for the service of
# the compose project.
cid() {
  case "$1" in
    compose) edocker ps -q --no-trunc --filter label=com.docker.compose.service=tierplan --filter status=running | head -n 1 ;;
    *) edocker inspect -f '{{.Id}}' "$1" 2>/dev/null ;;
  esac
}

tcurl() { curl --cacert "${WORK}/server.crt" --connect-to "localhost:7480:127.0.0.1:${PORT}" --max-time 30 "$@"; }

# fetch_cert CID reads the certificate the server made, through the process's own view of its files.
fetch_cert() {
  local pid
  pid="$(edocker inspect -f '{{.State.Pid}}' "$1" 2>/dev/null)" || return 1
  [ "${pid:-0}" -gt 0 ] || return 1
  eng cat "/proc/${pid}/root/data/tls/server.crt" >"${WORK}/server.crt" 2>/dev/null \
    && grep -q 'BEGIN CERTIFICATE' "${WORK}/server.crt"
}

# server_up WHAT waits until the server answers over its own certificate.
server_up() {
  local c _
  for _ in $(seq 1 120); do
    c="$(cid "$1" || true)"
    if [ -n "${c}" ] && fetch_cert "${c}" && tcurl -sSf -o /dev/null "${PUBLIC}/healthz" 2>/dev/null; then
      return 0
    fi
    sleep 1
  done
  return 1
}

# api METHOD PATH sets HTTP_CODE and API_BODY, with the session of the last sign-in. With a third
# argument, the body is read from standard input.
api() {
  local -a body=()
  [ -z "${3:-}" ] || body=(-H 'Content-Type: application/json' --data-binary @-)
  : >"${WORK}/api.out"
  HTTP_CODE="$(tcurl -sS -o "${WORK}/api.out" -w '%{http_code}' -b "${WORK}/jar" -c "${WORK}/jar" -X "$1" \
    -H "Origin: ${PUBLIC}" -H "@${WORK}/csrf" "${body[@]}" "${PUBLIC}$2")" || HTTP_CODE="curl-failed"
  API_BODY="$(cat "${WORK}/api.out")"
}

# complete_setup WHAT claims the new instance. The token and the password go on standard input.
complete_setup() {
  local token="" code _
  for _ in $(seq 1 60); do
    token="$(edocker exec "$(cid "$1")" tierplan setup-token 2>/dev/null)" && [ -n "${token}" ] && break
    sleep 1
  done
  [ -n "${token}" ] || return 1
  rm -f "${WORK}/jar"
  code="$(T="${token}" P="${ADMIN_PW}" jq -cn --arg url "${PUBLIC}" \
    '{token: env.T, username: "admin", password: env.P, instanceName: "Manual steps smoke", publicUrl: $url}' \
    | tcurl -sS -o "${WORK}/setup.json" -w '%{http_code}' -c "${WORK}/jar" -H 'Content-Type: application/json' \
      -H "Origin: ${PUBLIC}" --data-binary @- "${PUBLIC}/api/setup/complete")" || return 1
  [ "${code}" = 200 ] || return 1
  printf 'X-CSRF-Token: %s\n' "$(jq -r .csrfToken "${WORK}/setup.json")" >"${WORK}/csrf"
}

# sign_in signs in anew with the account that complete_setup made.
sign_in() {
  local code
  rm -f "${WORK}/jar"
  code="$(P="${ADMIN_PW}" jq -cn '{username: "admin", password: env.P}' \
    | tcurl -sS -o "${WORK}/login.json" -w '%{http_code}' -c "${WORK}/jar" -H 'Content-Type: application/json' \
      -H "Origin: ${PUBLIC}" --data-binary @- "${PUBLIC}/api/auth/login")" || return 1
  [ "${code}" = 200 ] || return 1
  printf 'X-CSRF-Token: %s\n' "$(jq -r .csrfToken "${WORK}/login.json")" >"${WORK}/csrf"
}

# A team is the entry that shows whether the data is there.
make_team() {
  jq -cn --arg name "$1" '{name: $name}' >"${WORK}/team.json"
  api POST /api/teams body <"${WORK}/team.json"
  [[ "${HTTP_CODE}" = 20[01] ]]
}
has_team() {
  api GET /api/teams
  [ "${HTTP_CODE}" = 200 ] && jq -e --arg name "$1" '[.. | objects | .name? // empty] | index($name) != null' <<<"${API_BODY}" >/dev/null
}

# wait_offer starts a check for releases, or joins the one the server started, and waits for the
# offer. A 429 means that one was started within the last minute.
wait_offer() {
  local i code=""
  api POST /api/settings/releases/check
  for i in $(seq 1 300); do
    api GET /api/settings/releases
    if [ "${HTTP_CODE}" = 200 ] && jq -e '.offer != null and .checking == false' <<<"${API_BODY}" >/dev/null; then
      return 0
    fi
    code="$(jq -r '.lastErrorCode // empty' <<<"${API_BODY}" 2>/dev/null || true)"
    if ((i % 75 == 0)) && [ -n "${code}" ]; then
      api POST /api/settings/releases/check
    fi
    sleep 1
  done
  echo "manual-steps-smoke: no release was offered${code:+, the last check failed with ${code}}" >&2
  return 1
}

# read_routes reads both routes into ${WORK}/install.json and readiness.json.
read_routes() {
  api GET /api/settings/install
  [ "${HTTP_CODE}" = 200 ] || return 1
  printf '%s' "${API_BODY}" >"${WORK}/install.json"
  api GET /api/settings/update-readiness
  [ "${HTTP_CODE}" = 200 ] || return 1
  printf '%s' "${API_BODY}" >"${WORK}/readiness.json"
}

server_warnings() {
  local c
  c="$(cid "$1" || true)"
  [ -n "${c}" ] || return 0
  edocker logs "${c}" 2>&1 | grep -E 'WARN|ERROR' | grep -vi token | tail -n 15 | redact >&2 || true
}

# start PART WHAT: the server is up, claimed, holds an entry, has the offer and has answered.
start() {
  if ! server_up "$2"; then
    bad "$1: the server answers" "no /healthz within 120 seconds"
  elif ! complete_setup "$2"; then
    bad "$1: setup" "it could not be completed"
  elif ! make_team made-before; then
    bad "$1: an entry is made" "HTTP ${HTTP_CODE}"
  elif ! wait_offer; then
    bad "$1: a release is offered"
  elif ! read_routes; then
    bad "$1: both routes answer" "HTTP ${HTTP_CODE}"
  else
    return 0
  fi
  server_warnings "$2"
  return 1
}

field() { jq -r "$1" "${WORK}/install.json"; }
step_command() { jq -r --arg kind "$1" '.manual.steps[] | select(.kind == $kind) | .command' "${WORK}/install.json"; }

# check_steps PART KIND...: the answer has these steps, in this order.
check_steps() {
  local part="$1" got
  shift
  got="$(field '[.manual.steps[].kind] | join(" ")')"
  if [ "${got}" = "$*" ]; then
    pass "${part}: the steps are $*"
  else
    bad "${part}: the steps" "got ${got}, want $*"
    return 1
  fi
}

# run_on PART STEP COMMAND [FOLDER] runs one command in a shell of the engine, in the folder.
run_on() {
  if eng sh -c "cd '${4:-${ON_ENGINE}}' && $3" >"${WORK}/step.out" 2>&1; then
    pass "$1: step $2"
    return 0
  fi
  bad "$1: step $2" "$(tail -n 3 "${WORK}/step.out" | redact | tr '\n' ' ')"
  return 1
}

healthy() {
  local _
  for _ in $(seq 1 120); do
    [ "$(edocker inspect -f '{{.State.Health.Status}}' "$1" 2>/dev/null)" = healthy ] && return 0
    sleep 1
  done
  return 1
}

# ---- the changes to a printed command ----

# with_next COMMAND prints the command with the pinned reference exchanged for the local build. It
# fails unless the reference is there exactly once.
with_next() {
  local rest="${1//"${REF}"/}"
  [ $((${#1} - ${#rest})) -eq ${#REF} ] || return 1
  printf '%s' "${1//"${REF}"/"${NEXT_TAG}"}"
}

# typed prints the lines that give the command's SET_ variables their values.
typed() { printf "SET_SHAPE_CANARY='%s'\nSET_SHAPE_OTHER='%s'\n" "${CANARY}" "${OTHER_VALUE}"; }

# unguarded COMMAND prints the command without the line that stops the shell.
unguarded() { grep -v 'COMPLETE_THIS_COMMAND' <<<"$1"; }

# complete_run COMMAND prints the docker run command as a person completes it.
complete_run() {
  typed
  unguarded "$1"
}

# ---- the backup, typed into a terminal ----

# The command is run as a person runs it who is in a shell on the host: through a pseudo-terminal.
# It waits three seconds, types the passphrase and presses Enter, and reports what the terminal
# showed. The terminal's text is compared here and is not printed, but for what came before the
# typing, which cannot hold the passphrase.
cat >"${WORK}/terminal.py" <<'PY'
import json, os, pty, select, signal, sys, time

engine, command, secret_file = sys.argv[1], sys.argv[2], sys.argv[3]
with open(secret_file) as f:
    secret = f.read().strip()

pid, fd = pty.fork()
if pid == 0:
    os.execvp("docker", ["docker", "exec", "-it", engine, "sh", "-c", command])

def read_for(seconds):
    shown, end = b"", time.monotonic() + seconds
    while time.monotonic() < end:
        if not select.select([fd], [], [], 0.1)[0]:
            continue
        try:
            chunk = os.read(fd, 4096)
        except OSError:
            chunk = b""
        if not chunk:
            time.sleep(0.1)
            break
        shown += chunk
    return shown

before = read_for(3)
done, status = os.waitpid(pid, os.WNOHANG)
waited = done == 0
os.write(fd, secret.encode() + b"\r")
after, end = b"", time.monotonic() + 120
while not done and time.monotonic() < end:
    after += read_for(0.5)
    done, status = os.waitpid(pid, os.WNOHANG)
if done:
    after += read_for(0.5)
    code = os.waitstatus_to_exitcode(status)
else:
    os.kill(pid, signal.SIGKILL)
    code = -1

rest = after.replace(secret.encode(), b"", 1)
print(json.dumps({
    "waited": waited,
    "before": before.decode(errors="replace")[:300],
    "echoed": secret.encode() in after,
    "after": rest.decode(errors="replace").replace(secret, "<passphrase>").strip()[:300],
    "exit": code,
}))
PY

# opens FOLDER tells whether tierplan restore opens the backup in the folder of the engine with the
# passphrase. It restores into a new data directory of its own, which goes with its container.
opens() {
  printf '%s\n' "$1" | eng_in docker run --rm -i -v "${2}:/backup:ro" "${NEXT_TAG}" \
    restore "/backup/${BACKUP_FILE}" >"${WORK}/restore.out" 2>&1
}

# backup_piped PART FOLDER: the printed command with the passphrase on standard input.
backup_piped() {
  local command
  command="$(step_command backup)"
  eng rm -f "$2/${BACKUP_FILE}"
  if printf '%s\n' "${BACKUP_PW}" | eng_in sh -c "cd '$2' && ${command}" >"${WORK}/step.out" 2>&1; then
    check "$1: step backup, and the file is not empty" eng test -s "$2/${BACKUP_FILE}"
  else
    bad "$1: step backup" "$(tail -n 3 "${WORK}/step.out" | redact | tr '\n' ' ')"
    return 1
  fi
}

backup_typed() {
  local part="docker run" result
  printf '%s' "${BACKUP_PW}" >"${WORK}/passphrase"
  result="$(python3 -I "${WORK}/terminal.py" "${ENGINE}" "cd ${ON_ENGINE} && $(step_command backup)" "${WORK}/passphrase")" \
    || { bad "${part}: step backup in a terminal" "the terminal could not be driven"; return 1; }
  echo "  the terminal: $(jq -c . <<<"${result}" | redact)"
  check "${part}: backup in a terminal: it waits for the passphrase" holds '.waited' <<<"${result}"
  check "${part}: backup in a terminal: nothing is shown before the typing (no prompt)" \
    holds '.before == ""' <<<"${result}"
  check "${part}: backup in a terminal: what is typed shows on screen" holds '.echoed' <<<"${result}"
  check "${part}: backup in a terminal: the command ends with 0" holds '.exit == 0' <<<"${result}"
  check "${part}: the backup file is not empty" eng test -s "${ON_ENGINE}/${BACKUP_FILE}"
  check "${part}: tierplan restore opens it with the typed passphrase" opens "${BACKUP_PW}" "${ON_ENGINE}"
  if opens "not-${BACKUP_PW}" "${ON_ENGINE}"; then
    bad "${part}: tierplan restore refuses another passphrase"
  else
    pass "${part}: tierplan restore refuses another passphrase"
  fi
}

# ---- Part 1: docker run ----

# The data directory of the volume, as the engine holds it.
data_dir() { edocker volume inspect -f '{{.Mountpoint}}' "${VOLUME}"; }

# incomplete NAME SCRIPT: the run command that is not complete starts nothing.
incomplete() {
  local before after status=0
  before="$(edocker ps -a --no-trunc --format '{{.ID}} {{.Names}} {{.State}}' | sort)"
  printf '%s\n' "$2" | eng_in sh -s >"${WORK}/step.out" 2>&1 || status=$?
  after="$(edocker ps -a --no-trunc --format '{{.ID}} {{.Names}} {{.State}}' | sort)"
  if [ "${status}" != 0 ] && [ "${before}" = "${after}" ] \
    && grep -qE 'add the missing options listed above|type the value of' "${WORK}/step.out" \
    && ! grep -q 'Conflict' "${WORK}/step.out"; then
    pass "docker run: $1 starts nothing (exit ${status})"
  else
    bad "docker run: $1 starts nothing" "exit ${status}, $(tail -n 2 "${WORK}/step.out" | redact | tr '\n' ' ')"
  fi
}

# has_variable VALUE_LINE: the server's container has this variable once.
has_variable() {
  [ "$(edocker inspect -f '{{range .Config.Env}}{{println .}}{{end}}' "${NAME}" | grep -cFx -- "$1")" = 1 ]
}

# page COMMAND prints a command of "Going back" as the page words it, with the names of the answer.
page() {
  jq -r --arg key "$1" '.settings.about.install.back.command[$key]' "${PAGE_WORDS}" \
    | sed -e "s/{{name}}/${PAGE_NAME}/g" -e "s/{{oldName}}/${PAGE_OLD}/g" -e "s/{{policy}}/${PAGE_POLICY}/g"
}

part_docker_run() {
  local part="docker run" run next_run kind old data ref_version snapshot list restore
  edocker network create "${NETWORK}" >/dev/null
  edocker volume create "${VOLUME}" >/dev/null
  edocker run -d --name "${NAME}" --restart always -p 7480:7480 -v "${VOLUME}:/data" -v "${SOCKET}:${SOCKET}" \
    -e "SHAPE_CANARY=${CANARY}" -e "SHAPE_OTHER=${OTHER_VALUE}" "${BASE_TAG}" >/dev/null \
    || { bad "${part}: starts"; return 0; }
  edocker network connect "${NETWORK}" "${NAME}"
  start "${part}" "${NAME}" || return 0

  VERSION="$(field .manual.version)"
  check_steps "${part}" backup pull stop restart_off rename run connect logs || return 0
  REF="$(step_command pull)"
  REF="${REF#docker pull }"
  if [[ "${REF}" =~ ^ghcr\.io/ianglennon/tierplan:${VERSION#v}@sha256:[0-9a-f]{64}$ ]]; then
    pass "${part}: the offer is ${VERSION}, pinned by digest (${REF##*@})"
  else
    bad "${part}: the offer is pinned by digest" "got ${REF}"
    return 0
  fi
  check "${part}: the two variables are named as missing, and nothing else" \
    holds '.manual.missingEnv == ["SHAPE_CANARY","SHAPE_OTHER"] and .manual.missingOptions == []' "${WORK}/install.json"
  check "${part}: before the pull, the image is the one check that does not pass" \
    holds '[.checks[] | select(.state != "passed") | [.id, .reason]] == [["pulled", "not_pulled"]]' "${WORK}/readiness.json"
  PAGE_NAME="$(field .container)"
  PAGE_OLD="$(field .manual.oldName)"
  PAGE_POLICY="$(field .manual.restartPolicy)"
  run="$(step_command run)"
  cp "${WORK}/server.crt" "${WORK}/old.crt"
  cp "${WORK}/install.json" "${WORK}/first.json"

  backup_typed || return 0

  run_on "${part}" pull "$(step_command pull)" || return 0
  check "${part}: the pulled image has the printed digest" \
    holds --arg want "ghcr.io/ianglennon/tierplan@${REF##*@}" 'index($want) != null' \
    <<<"$(edocker image inspect -f '{{json .RepoDigests}}' "${REF}")"
  ref_version="$(edocker run --rm "${REF}" version | awk '{print $1}')"
  check "${part}: the pinned reference is the offered version (${ref_version})" test "${ref_version}" = "${VERSION}"
  if read_routes; then
    check "${part}: after the pull, five checks pass and one click is possible" \
      holds '(.checks | length) == 5 and all(.checks[]; .state == "passed") and .capability == "yes"' \
      "${WORK}/readiness.json"
  else
    bad "${part}: both routes answer after the pull" "HTTP ${HTTP_CODE}"
  fi
  cp "${WORK}/first.json" "${WORK}/install.json"

  # As the page tells people to, the command is looked at before anything is stopped (D-44).
  incomplete "the command as printed" "${run}"
  incomplete "the command without the line that stops it, with no value typed," "$(unguarded "${run}")"
  incomplete "the command with the values typed and the line left in" "$(typed; printf '%s\n' "${run}")"

  for kind in stop restart_off rename; do
    run_on "${part}" "${kind}" "$(step_command "${kind}")" || return 0
  done
  # The stand-in for the snapshot of a version that changes the database: TierPlan is stopped here.
  data="$(data_dir)"
  snapshot="tierplan-${RUNNING}-$(date -u +%Y%m%dT%H%M%SZ).db"
  eng mkdir -p "${data}/backups"
  eng cp "${data}/tierplan.db" "${data}/backups/${snapshot}"

  if ! next_run="$(with_next "${run}")"; then
    bad "${part}: step run" "the pinned reference is not in it exactly once"
    return 0
  fi
  if complete_run "${next_run}" | eng_in sh -e -s >"${WORK}/step.out" 2>&1; then
    pass "${part}: step run, completed"
  else
    bad "${part}: step run, completed" "$(tail -n 3 "${WORK}/step.out" | redact | tr '\n' ' ')"
    return 0
  fi
  run_on "${part}" connect "$(step_command connect)" || return 0
  run_on "${part}" logs "$(step_command logs)" || return 0

  if ! server_up "${NAME}"; then
    bad "${part}: the new server answers" "no /healthz within 120 seconds"
    server_warnings "${NAME}"
    return 0
  fi
  check "${part}: the new container is healthy" healthy "${NAME}"
  check "${part}: the new container runs the new image" \
    test "$(edocker inspect -f '{{.Config.Image}} {{.Image}}' "${NAME}")" = "${NEXT_TAG} ${NEXT_ID}"
  check "${part}: it has both networks" \
    test "$(edocker inspect -f '{{json .NetworkSettings.Networks}}' "${NAME}" | jq -r 'keys | join(" ")')" = "bridge ${NETWORK}"
  check "${part}: it has the first variable" has_variable "SHAPE_CANARY=${CANARY}"
  check "${part}: it has the second variable" has_variable "SHAPE_OTHER=${OTHER_VALUE}"
  check "${part}: its restart policy is the old one's" \
    test "$(edocker inspect -f '{{.HostConfig.RestartPolicy.Name}}' "${NAME}")" = always
  check "${part}: it has the same certificate" cmp -s "${WORK}/old.crt" "${WORK}/server.crt"
  if sign_in; then pass "${part}: the same admin signs in"; else bad "${part}: the same admin signs in"; fi
  check "${part}: the entry made before is there" has_team made-before
  old="$(edocker inspect -f '{{.State.Running}} {{.HostConfig.RestartPolicy.Name}} {{.Image}}' "${NAME}-${RUNNING}" 2>/dev/null || true)"
  if [ "${old}" = "false no ${BASE_ID}" ]; then
    pass "${part}: the old container is stopped, called ${NAME}-${RUNNING}, with restart policy no"
  else
    bad "${part}: the old container is stopped, called ${NAME}-${RUNNING}, with restart policy no" "got ${old:-nothing}"
  fi
  # Something that only the new version saved, which a rollback to the snapshot takes away again.
  if make_team made-after; then pass "${part}: the new version saves an entry"; else bad "${part}: the new version saves an entry"; fi

  # A restart of the engine starts only the new one (D-38, D-53).
  docker restart -t 60 "${ENGINE}" >/dev/null || { bad "${part}: the engine restarts"; return 0; }
  if ! engine_up || ! server_up "${NAME}"; then
    bad "${part}: after a restart of the engine the new TierPlan answers"
    return 0
  fi
  pass "${part}: after a restart of the engine the new TierPlan answers"
  check "${part}: after the restart only the new TierPlan runs" \
    test "$(edocker ps --format '{{.Names}}' | tr '\n' ' ')" = "${NAME} "
  check "${part}: after the restart the old one is still stopped" \
    test "$(edocker inspect -f '{{.State.Running}}' "${NAME}-${RUNNING}")" = false

  # ---- going back, as the page describes it ----
  run_on "${part}" "back: stop the new container" "$(page stop)" || return 0
  run_on "${part}" "back: remove it" "$(page remove)" || return 0
  # "Restore the database snapshot. See Rolling back.": the snapshot over the database, without the
  # newer write-ahead log, while nothing runs.
  data="$(data_dir)"
  check "${part}: back: no server runs on the data" test -z "$(edocker ps -q)"
  # The new container is gone, so the second container takes the volume from the old one.
  list="${LIST_SNAPSHOTS/--volumes-from tierplan /--volumes-from ${NAME}-${RUNNING} }"
  restore="${RESTORE_SNAPSHOT/--volumes-from tierplan /--volumes-from ${NAME}-${RUNNING} }"
  restore="${restore/SNAPSHOT/${snapshot}}"
  run_on "${part}" "back: list the snapshots" "${list}" || return 0
  check "${part}: back: the list names the snapshot" grep -qF -- "${snapshot}" "${WORK}/step.out"
  # An empty write-ahead log, so that there is one for the command to delete.
  eng touch "${data}/tierplan.db-wal"
  run_on "${part}" "back: restore the snapshot" "${restore}" || return 0
  check "${part}: back: the database is the snapshot" eng cmp -s "${data}/backups/${snapshot}" "${data}/tierplan.db"
  check "${part}: back: no write-ahead log is left" eng test ! -e "${data}/tierplan.db-wal"
  run_on "${part}" "back: rename the old container" "$(page rename)" || return 0
  run_on "${part}" "back: put its restart policy back" "$(page policy)" || return 0
  run_on "${part}" "back: start it" "$(page start)" || return 0
  if ! server_up "${NAME}"; then
    bad "${part}: back: the old server answers" "no /healthz within 120 seconds"
    server_warnings "${NAME}"
    return 0
  fi
  pass "${part}: back: the old server answers"
  check "${part}: back: it is the old container, on the old image" \
    test "$(edocker inspect -f '{{.Image}}' "${NAME}")" = "${BASE_ID}"
  check "${part}: back: it has restart policy always again" \
    test "$(edocker inspect -f '{{.HostConfig.RestartPolicy.Name}}' "${NAME}")" = always
  if sign_in; then pass "${part}: back: the same admin signs in"; else bad "${part}: back: the same admin signs in"; fi
  check "${part}: back: the entry made before is there" has_team made-before
  if has_team made-after; then
    bad "${part}: back: what was saved after the upgrade is gone with the snapshot"
  else
    pass "${part}: back: what was saved after the upgrade is gone with the snapshot"
  fi
}

# ---- Part 2: compose ----

# containers lists every container of the engine by name.
containers() { edocker ps -a --format '{{.Names}}' | sort | tr '\n' ' '; }

part_compose() {
  local part=compose file line other other_id up dry names
  # What part 1 made goes, so that the port is free. It is this engine only.
  edocker ps -aq | while read -r c; do edocker rm -f "${c}" </dev/null >/dev/null; done

  eng_in sh -c "cat >'${COMPOSE_DIR}/compose.yaml'" <<YAML
services:
  other:
    image: ${OTHER_TAG}
    environment:
      TIERPLAN_RELEASE_CHECK: "off"
      OTHER_SETTING: one
  tierplan:
    image: ${BASE_TAG}
    restart: unless-stopped
    depends_on:
      - other
    ports:
      - "7480:7480"
    volumes:
      - data:/data
      - ${SOCKET}:${SOCKET}
volumes:
  data:
YAML
  eng sh -c "cd '${COMPOSE_DIR}' && docker compose up -d" >/dev/null 2>&1 || { bad "${part}: starts"; return 0; }
  start "${part}" compose || return 0
  names="$(containers)"
  check_steps "${part}" backup edit_image compose_pull compose_up logs || return 0
  check "${part}: before the pull, readiness has no other check open than the image" \
    holds '[.checks[] | select(.state != "passed") | .id] - ["pulled"] == []' "${WORK}/readiness.json"
  REF="$(step_command edit_image)"
  REF="${REF#image: }"
  up="$(step_command compose_up)"
  check "${part}: the up command names TierPlan's service only (--no-deps)" grep -q -- ' up -d --no-deps tierplan$' <<<"${up}"
  file="$(jq -r '.manual.steps[] | select(.kind == "edit_image") | .files[0]' "${WORK}/install.json")"
  check "${part}: the step names the file in the folder with a space" test "${file}" = "${COMPOSE_DIR}/compose.yaml"
  cp "${WORK}/server.crt" "${WORK}/old.crt"

  backup_piped "${part}" "${COMPOSE_DIR}" || return 0

  # The other service's configuration in the file changes after it was started.
  other="$(edocker ps -a --format '{{.Names}}' --filter label=com.docker.compose.service=other)"
  other_id="$(edocker inspect -f '{{.Id}}' "${other}")"
  eng sed -i 's/OTHER_SETTING: one/OTHER_SETTING: two/' "${file}"
  # Without --no-deps compose would recreate it, so the check below can fail.
  dry="$(eng sh -c "cd '${COMPOSE_DIR}' && ${up/ --no-deps/ --dry-run}" 2>&1 || true)"
  check "${part}: without --no-deps compose would recreate the other service (dry run)" \
    grep -qE "${other} +Recreate" <<<"${dry}"

  # The printed image line, in the place of TierPlan's old one.
  line="$(step_command edit_image)"
  eng sed -i "s|image: ${BASE_TAG}\$|${line}|" "${file}"
  check "${part}: step edit_image" test "$(eng grep -cF "    ${line}" "${file}")" = 1
  run_on "${part}" compose_pull "$(step_command compose_pull)" "${COMPOSE_DIR}" || return 0
  # Then the reference is exchanged for the local build.
  if ! line="$(with_next "${line}")" || ! eng sed -i "s|image: ${REF}\$|${line}|" "${file}" \
    || [ "$(eng grep -cFx "    image: ${NEXT_TAG}" "${file}")" != 1 ]; then
    bad "${part}: the image line is exchanged for the local build"
    return 0
  fi
  run_on "${part}" compose_up "${up}" "${COMPOSE_DIR}" || return 0
  run_on "${part}" logs "$(step_command logs)" "${COMPOSE_DIR}" || return 0

  if ! server_up compose; then
    bad "${part}: the new server answers" "no /healthz within 120 seconds"
    server_warnings compose
    return 0
  fi
  check "${part}: the new container runs the new image" \
    test "$(edocker inspect -f '{{.Image}}' "$(cid compose)")" = "${NEXT_ID}"
  check "${part}: it has the same certificate" cmp -s "${WORK}/old.crt" "${WORK}/server.crt"
  if sign_in; then pass "${part}: the same admin signs in"; else bad "${part}: the same admin signs in"; fi
  check "${part}: the entry made before is there" has_team made-before
  check "${part}: the other service was not recreated" \
    test "$(edocker inspect -f '{{.Id}} {{.State.Running}}' "${other}")" = "${other_id} true"
  check "${part}: the project has the same two containers and no second set" test "$(containers)" = "${names}"
  check "${part}: the engine has one data volume of the project" \
    test "$(edocker volume ls -q --filter label=com.docker.compose.volume=data | wc -l)" = 1

  # ---- going back, as the page describes it ----
  PAGE_NAME="$(field .container)" PAGE_OLD="" PAGE_POLICY=""
  run_on "${part}" "back: stop TierPlan" "$(page stop)" || return 0
  check "${part}: back: TierPlan is stopped" test -z "$(cid compose)"
  # No snapshot to restore: the two builds have the same database.
  eng sed -i "s|image: ${NEXT_TAG}\$|image: ${BASE_TAG}|" "${file}"
  run_on "${part}" "back: the same up command with the old image line" "${up}" "${COMPOSE_DIR}" || return 0
  if ! server_up compose; then
    bad "${part}: back: the old server answers" "no /healthz within 120 seconds"
    return 0
  fi
  pass "${part}: back: the old server answers"
  check "${part}: back: it runs the old image" test "$(edocker inspect -f '{{.Image}}' "$(cid compose)")" = "${BASE_ID}"
  if sign_in; then pass "${part}: back: the same admin signs in"; else bad "${part}: back: the same admin signs in"; fi
  check "${part}: back: the entry made before is there" has_team made-before
  check "${part}: back: the other service was not recreated" \
    test "$(edocker inspect -f '{{.Id}}' "${other}")" = "${other_id}"
}

VERSION="" REF="" PAGE_NAME="" PAGE_OLD="" PAGE_POLICY=""
part_docker_run
part_compose

if [ "${FAILURES}" -ne 0 ]; then
  echo "MANUAL STEPS SMOKE FAIL: ${FAILURES} check(s)"
  exit 1
fi
echo "MANUAL STEPS SMOKE PASS"
