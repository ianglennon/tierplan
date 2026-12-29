#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# SPDX-FileCopyrightText: 2026 The TierPlan Authors
#
# Every install shape on the real engines of the dev swarm (SELF-01, SELF-02; D-29, D-32, D-48),
# with a build that is older than the published release, so that there is a real offer. One
# after another, on the first manager unless named:
#
#   docker run as in the README; docker compose with a file in a folder whose name has a space;
#   a swarm service made by hand; the stack of docs/install-in-swarm.md; a service on the worker;
#   docker run without the socket; docker run in the network of another container; docker run
#   with --rm and /data on tmpfs.
#
# For each it completes the setup, waits for the release check to offer the newer release, reads
# GET /api/settings/install and GET /api/settings/update-readiness and compares them with what that
# shape has to give. The version and the digest are asked of the registry by this script itself.
# It also shows that ten reads of both routes leave the containers, images, volumes, services and
# nodes as they were.
#
# For docker run, compose and the service made by hand it then runs the manual steps the answer
# gives, in order and as they are written, and checks that the new container has the data, the
# mounts, the ports and the restart policy. Two things are not as written, because the published
# release may refuse the database of this build: the pinned image reference is replaced by a local
# image of the same build, and the pull steps are left out. The service update gets
# --no-resolve-image, which keeps swarm from asking the registry for that image.
#
# One PASS or FAIL line per check, "INSTALL SHAPE SMOKE PASS" at the end, else "INSTALL SHAPE
# SMOKE FAIL" and exit 1. Everything it makes has the prefix tierplan-shape- and the label
# tierplan.ci.owner, and is removed on exit. It refuses to start when something with the prefix
# and without the label exists. One run at a time: it holds a lock file of the host, since it starts
# by removing what an earlier run left. It contacts the dev swarm's nodes and the hosts of the
# release check, and no other host.
#
# Run it with `make install-shape-smoke`, which builds the image as v0.3.0. It needs the dev swarm
# (scripts/dev-swarm.sh up), Docker with buildx, curl, jq and openssl. It is not part of CI.
#
# Environment (all optional): IMAGE (default tierplan:e2e), TIERPLAN_CI_OWNER (the label's value),
# INSTALL_SHAPE_DOCKER (the docker command; a test hook for scripts/test-scripts.sh),
# INSTALL_SHAPE_LOCK (the lock file, default /tmp/tierplan-shape-smoke.lock).
set -euo pipefail

cd "$(dirname "$0")/.."

IMAGE="${IMAGE:-tierplan:e2e}"
OWNER="${TIERPLAN_CI_OWNER:-local-$$}"
LABEL_KEY=tierplan.ci.owner
LABEL="${LABEL_KEY}=${OWNER}"
PREFIX=tierplan-shape-
BASE_TAG=tierplan-shape:v0.3.0
NEXT_TAG=tierplan-shape:next
M1=tierplan-dev-m1
W1=tierplan-dev-w1
NODES=(tierplan-dev-m1 tierplan-dev-m2 tierplan-dev-m3 tierplan-dev-w1)
REPOSITORY=ghcr.io/ianglennon/tierplan
SOCKET=/var/run/docker.sock
# The name TierPlan's own certificate always has. curl connects it to the node's address.
PUBLIC=https://localhost:7480
ON_NODE=/root/tierplan-shape-work
COMPOSE_DIR="/root/tierplan-shape-compose dir"
RM_WAIT=90

docker() {
  if [ -n "${INSTALL_SHAPE_DOCKER:-}" ]; then
    "${INSTALL_SHAPE_DOCKER}" "$@"
  else
    command docker "$@"
  fi
}

refuse() {
  echo "FAIL: $*"
  echo "INSTALL SHAPE SMOKE FAIL: $*" >&2
  exit 1
}

for tool in curl jq openssl awk sed flock; do
  command -v "${tool}" >/dev/null || refuse "${tool} is required"
done
# The lock is held until the script ends. Without it, the removal of what a stopped run left would
# take the installs of a run that is still going.
LOCK="${INSTALL_SHAPE_LOCK:-/tmp/tierplan-shape-smoke.lock}"
exec 9>>"${LOCK}" || refuse "the lock file ${LOCK} cannot be opened"
flock -n 9 || refuse "another run of install-shape-smoke holds ${LOCK}; wait for it to end"
docker image inspect "${IMAGE}" >/dev/null 2>&1 \
  || refuse "the image ${IMAGE} is not built; run make install-shape-smoke"
for n in "${NODES[@]}"; do
  [ "$(docker container inspect -f '{{index .Config.Labels "tierplan.dev-swarm"}} {{.State.Running}}' "${n}" 2>/dev/null || true)" = "true true" ] \
    || refuse "the dev swarm nodes are not running (${n}); run scripts/dev-swarm.sh up"
done

# ---- the nodes ----

on() { local n="$1"; shift; docker exec "${n}" "$@" </dev/null; }
on_in() { local n="$1"; shift; docker exec -i "${n}" "$@"; } # for a command that reads standard input
ndocker() { local n="$1"; shift; on "${n}" docker "$@"; }
node_ip() { docker container inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' "$1"; }

# ---- refusals, before anything is made ----

# unlabelled prints what has the prefix and not the label: docker's list by name, less the same
# list by name and label.
unlabelled() {
  local where="$1" all labelled
  shift
  local -a run=(docker)
  [ "${where}" = host ] || run=(ndocker "${where}")
  all="$("${run[@]}" "$@" | sort)"
  labelled="$("${run[@]}" "$@" --filter "label=${LABEL_KEY}" | sort)"
  comm -23 <(printf '%s\n' "${all}") <(printf '%s\n' "${labelled}") | sed '/^$/d'
}

foreign="$(
  unlabelled host images --format '{{.Repository}}:{{.Tag}}' --filter 'reference=tierplan-shape:*'
  for n in "${M1}" "${W1}"; do
    unlabelled "${n}" images --format '{{.Repository}}:{{.Tag}}' --filter 'reference=tierplan-shape:*'
    unlabelled "${n}" ps -a --format '{{.Names}}' --filter "name=${PREFIX}"
    unlabelled "${n}" volume ls --format '{{.Name}}' --filter "name=${PREFIX}"
    unlabelled "${n}" network ls --format '{{.Name}}' --filter "name=${PREFIX}"
  done
  unlabelled "${M1}" service ls --format '{{.Name}}' --filter "name=${PREFIX}"
)"
[ -z "${foreign}" ] || refuse "something with the prefix ${PREFIX} is not this script's: $(tr '\n' ' ' <<<"${foreign}")"

# ---- state and clean-up ----

umask 077
WORK="$(mktemp -d)"
FAILURES=0

pass() { echo "PASS: $*"; }
bad() {
  echo "FAIL: $1${2:+ ($2)}"
  FAILURES=$((FAILURES + 1))
}

# leftovers lists what of this script's is still on the nodes.
leftovers() {
  local n
  for n in "${M1}" "${W1}"; do
    ndocker "${n}" ps -aq --filter "name=${PREFIX}" --filter "label=${LABEL_KEY}"
    ndocker "${n}" volume ls -q --filter "name=${PREFIX}" --filter "label=${LABEL_KEY}"
    ndocker "${n}" network ls -q --filter "name=${PREFIX}" --filter "label=${LABEL_KEY}"
  done
  ndocker "${M1}" service ls -q --filter "name=${PREFIX}" --filter "label=${LABEL_KEY}"
}

# remove_installs removes the stacks, services, containers, volumes and networks. A network and a
# volume are freed a moment after their task is gone, so it asks until nothing is left.
remove_installs() {
  local n _ ids stack
  for stack in $(ndocker "${M1}" stack ls --format '{{.Name}}' 2>/dev/null | grep "^${PREFIX}" || true); do
    ndocker "${M1}" stack rm "${stack}" >/dev/null 2>&1 || true
  done
  for _ in $(seq 1 "${RM_WAIT}"); do
    ids="$(ndocker "${M1}" service ls -q --filter "name=${PREFIX}" --filter "label=${LABEL_KEY}" || true)"
    # shellcheck disable=SC2086
    [ -z "${ids}" ] || ndocker "${M1}" service rm ${ids} >/dev/null 2>&1 || true
    for n in "${M1}" "${W1}"; do
      ids="$(ndocker "${n}" ps -aq --filter "name=${PREFIX}" --filter "label=${LABEL_KEY}" || true)"
      # shellcheck disable=SC2086
      [ -z "${ids}" ] || ndocker "${n}" rm -f -v ${ids} >/dev/null 2>&1 || true
      ids="$(ndocker "${n}" volume ls -q --filter "name=${PREFIX}" --filter "label=${LABEL_KEY}" || true)"
      # shellcheck disable=SC2086
      [ -z "${ids}" ] || ndocker "${n}" volume rm ${ids} >/dev/null 2>&1 || true
      ids="$(ndocker "${n}" network ls -q --filter "name=${PREFIX}" --filter "label=${LABEL_KEY}" || true)"
      # shellcheck disable=SC2086
      [ -z "${ids}" ] || ndocker "${n}" network rm ${ids} >/dev/null 2>&1 || true
    done
    [ -z "$(leftovers 2>/dev/null)" ] && return 0
    sleep 1
  done
  echo "install-shape-smoke: something of this script's could not be removed: $(leftovers 2>/dev/null | tr '\n' ' ')" >&2
  return 1
}

remove_all() {
  local n tag
  remove_installs || true
  for n in "${M1}" "${W1}"; do
    for tag in "${NEXT_TAG}" "${BASE_TAG}"; do
      ndocker "${n}" rmi "${tag}" >/dev/null 2>&1 || true
    done
    on "${n}" rm -rf "${ON_NODE}" "${COMPOSE_DIR}" >/dev/null 2>&1 || true
  done
  docker rmi "${NEXT_TAG}" "${BASE_TAG}" >/dev/null 2>&1 || true
}

cleanup() {
  remove_all
  rm -rf "${WORK}"
}
trap cleanup EXIT
trap 'exit 130' INT TERM

# What a stopped run left behind, with the label, goes first.
remove_all

for n in "${M1}" "${W1}"; do
  [ -z "$(ndocker "${n}" ps -q --filter publish=7480)" ] || refuse "port 7480 is already published on ${n}"
done
if ndocker "${M1}" service ls --format '{{.Ports}}' | grep -q ':7480->'; then
  refuse "a service of the swarm already publishes port 7480"
fi

# others is what is not this script's in the swarm: the services, with the number of each change.
others() {
  local ids
  ndocker "${M1}" service ls --format '{{.Name}} {{.Mode}} {{.Replicas}} {{.Image}}' | { grep -v "^${PREFIX}" || true; } | sort
  ids="$(ndocker "${M1}" service ls -q | tr '\n' ' ')"
  # shellcheck disable=SC2086
  [ -z "${ids}" ] || ndocker "${M1}" service inspect --format '{{.Spec.Name}} {{.Version.Index}}' ${ids} \
    | { grep -v "^${PREFIX}" || true; } | sort
}

# snapshot FILE writes the containers, images and volumes of both nodes, and the services and nodes
# of the swarm, without any column that counts time.
snapshot() {
  local n ids
  {
    for n in "${M1}" "${W1}"; do
      echo "== containers of ${n}"
      ndocker "${n}" ps -a --no-trunc --format '{{.ID}} {{.Names}} {{.Image}} {{.State}}' | sort
      echo "== images of ${n}"
      ndocker "${n}" images --no-trunc --digests --format '{{.Repository}} {{.Tag}} {{.Digest}} {{.ID}}' | sort
      echo "== volumes of ${n}"
      ndocker "${n}" volume ls --format '{{.Driver}} {{.Name}}' | sort
    done
    echo "== services"
    ndocker "${M1}" service ls --format '{{.ID}} {{.Name}} {{.Mode}} {{.Replicas}} {{.Image}}' | sort
    ids="$(ndocker "${M1}" service ls -q | tr '\n' ' ')"
    # shellcheck disable=SC2086
    [ -z "${ids}" ] || ndocker "${M1}" service inspect --format '{{.ID}} {{.Version.Index}}' ${ids} | sort
    echo "== nodes"
    ndocker "${M1}" node ls --format '{{.ID}} {{.Hostname}} {{.Status}} {{.Availability}}' | sort
  } >"$1"
}

OTHERS_BEFORE="$(others)"
snapshot "${WORK}/swarm.before"

# ---- the images ----

# Both carry the label, and differ in one label only: the second stands in for the release that a
# manual step names.
printf 'FROM %s\n' "${IMAGE}" \
  | docker buildx build --builder default --load -q --label "${LABEL}" -t "${BASE_TAG}" - >/dev/null \
  || refuse "could not tag ${IMAGE} as ${BASE_TAG}"
printf 'FROM %s\n' "${BASE_TAG}" \
  | docker buildx build --builder default --load -q --label tierplan.shape.next=true -t "${NEXT_TAG}" - >/dev/null \
  || refuse "could not make ${NEXT_TAG}"
RUNNING="$(docker run --rm --label "${LABEL}" "${BASE_TAG}" version | awk '{print $1}')"
[[ "${RUNNING}" =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]] \
  || refuse "${IMAGE} is not a release build (${RUNNING}); run make install-shape-smoke"
for n in "${M1}" "${W1}"; do
  docker save "${BASE_TAG}" | on_in "${n}" docker load >/dev/null || refuse "could not load ${BASE_TAG} into ${n}"
done
docker save "${NEXT_TAG}" | on_in "${M1}" docker load >/dev/null || refuse "could not load ${NEXT_TAG} into ${M1}"
NEXT_ID="$(ndocker "${M1}" image inspect -f '{{.Id}}' "${NEXT_TAG}")"
pass "images loaded (build ${RUNNING})"

# ---- what the registry says ----

registry_offer() {
  local token page="/v2/ianglennon/tierplan/tags/list?n=100" tags=""
  token="$(curl -fsS --max-time 30 'https://ghcr.io/token?scope=repository:ianglennon/tierplan:pull&service=ghcr.io' | jq -r .token)"
  printf 'Authorization: Bearer %s\n' "${token}" >"${WORK}/registry.hdr"
  while [ -n "${page}" ]; do
    tags+="$(curl -fsS --max-time 30 -D "${WORK}/tags.hdr" -H "@${WORK}/registry.hdr" "https://ghcr.io${page}" | jq -r '.tags[]')"$'\n'
    page="$(sed -n 's/^[Ll]ink: <\([^>]*\)>; *rel="next".*/\1/p' "${WORK}/tags.hdr" | tr -d '\r' | sed 's|^https://ghcr.io||')"
  done
  grep -E '^[0-9]+\.[0-9]+\.[0-9]+$' <<<"${tags}" | sort -V | tail -n 1
}
NEWEST="$(registry_offer)" || refuse "could not read the tag list of ${REPOSITORY}"
[ "v${NEWEST}" != "${RUNNING}" ] && [ "$(printf '%s\n%s\n' "${RUNNING#v}" "${NEWEST}" | sort -V | tail -n 1)" = "${NEWEST}" ] \
  || refuse "the registry has no release above ${RUNNING} (highest: ${NEWEST})"
VERSION="v${NEWEST}"
DIGEST="$(docker buildx imagetools inspect "${REPOSITORY}:${NEWEST}" --format '{{.Manifest.Digest}}')"
[[ "${DIGEST}" =~ ^sha256:[0-9a-f]{64}$ ]] || refuse "no digest for ${REPOSITORY}:${NEWEST}"
REF="${REPOSITORY}:${NEWEST}@${DIGEST}"
pass "the registry has ${VERSION} (${DIGEST})"

ADMIN_PW="$(openssl rand -hex 16)"
BACKUP_PW="$(openssl rand -hex 16)"
CANARY="canary-$(openssl rand -hex 12)"

# ---- the server of one install ----

# redact hides the canary in anything that is printed.
redact() { sed "s/${CANARY}/<canary>/g"; }

# cid NODE WHAT: the running container. WHAT is a container's name, or svc:NAME for the task of a
# swarm service.
cid() {
  case "$2" in
    svc:*) ndocker "$1" ps -q --no-trunc --filter "label=com.docker.swarm.service.name=${2#svc:}" --filter status=running | head -n 1 ;;
    *) ndocker "$1" inspect -f '{{.Id}}' "$2" 2>/dev/null ;;
  esac
}

tcurl() { curl --cacert "${WORK}/server.crt" --connect-to "localhost:7480:${SERVER_IP}:7480" --max-time 30 "$@"; }

# fetch_cert NODE CID reads the certificate the server made, through the process's own view of its
# files: docker cp cannot read a --tmpfs mount.
fetch_cert() {
  local pid
  pid="$(ndocker "$1" inspect -f '{{.State.Pid}}' "$2" 2>/dev/null)" || return 1
  [ "${pid:-0}" -gt 0 ] || return 1
  on "$1" cat "/proc/${pid}/root/data/tls/server.crt" >"${WORK}/server.crt" 2>/dev/null \
    && grep -q 'BEGIN CERTIFICATE' "${WORK}/server.crt"
}

# server_up NODE WHAT waits until the server answers over its own certificate.
server_up() {
  local c _
  SERVER_IP="$(node_ip "$1")"
  for _ in $(seq 1 120); do
    c="$(cid "$1" "$2" || true)"
    if [ -n "${c}" ] && fetch_cert "$1" "${c}" && tcurl -sSf -o /dev/null "${PUBLIC}/healthz" 2>/dev/null; then
      return 0
    fi
    sleep 1
  done
  return 1
}

# api METHOD PATH sets HTTP_CODE and API_BODY, with the session of the last sign-in.
api() {
  : >"${WORK}/api.out"
  HTTP_CODE="$(tcurl -sS -o "${WORK}/api.out" -w '%{http_code}' -b "${WORK}/jar" -c "${WORK}/jar" -X "$1" \
    -H "Origin: ${PUBLIC}" -H "@${WORK}/csrf" "${PUBLIC}$2")" || HTTP_CODE="curl-failed"
  API_BODY="$(cat "${WORK}/api.out")"
}

# complete_setup NODE CID claims the new instance. The token and the password go on standard input.
complete_setup() {
  local token="" code _
  for _ in $(seq 1 60); do
    token="$(ndocker "$1" exec "$2" tierplan setup-token 2>/dev/null)" && [ -n "${token}" ] && break
    sleep 1
  done
  [ -n "${token}" ] || return 1
  rm -f "${WORK}/jar"
  code="$(T="${token}" P="${ADMIN_PW}" jq -cn --arg url "${PUBLIC}" \
    '{token: env.T, username: "admin", password: env.P, instanceName: "Install shape smoke", publicUrl: $url}' \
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
  echo "install-shape-smoke: no release was offered${code:+, the last check failed with ${code}}" >&2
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

# server_warnings prints the last warnings of a server's log, without any line about a token.
server_warnings() {
  local c
  c="$(cid "$1" "$2" || true)"
  [ -n "${c}" ] || return 0
  ndocker "$1" logs "${c}" 2>&1 | grep -E 'WARN|ERROR' | grep -vi token | tail -n 15 | redact >&2 || true
}

# start NAME NODE WHAT: the server is up, claimed, has the offer and has answered both routes.
start() {
  if ! server_up "$2" "$3"; then
    bad "$1: the server answers" "no /healthz within 120 seconds"
  elif ! complete_setup "$2" "$(cid "$2" "$3")"; then
    bad "$1: setup" "it could not be completed"
  elif ! wait_offer; then
    bad "$1: a release is offered"
  elif ! read_routes; then
    bad "$1: both routes answer" "HTTP ${HTTP_CODE}"
  else
    return 0
  fi
  server_warnings "$2" "$3"
  return 1
}

# ---- what each answer has to be ----

same() { # NAME GOT WANT, both JSON
  local got want
  got="$(jq -cS . <<<"$2")"
  want="$(jq -cS . <<<"$3")"
  if [ "${got}" = "${want}" ]; then
    pass "$1"
  else
    bad "$1" "got $(redact <<<"${got}"), want ${want}"
  fi
}

field() { jq -c "$1" "${WORK}/install.json"; }
words() { jq -cn '$ARGS.positional' --args "$@"; }
# The name of a swarm task's container ends in an ID that nothing else knows.
CONTAINER='if .node != null then (.container | sub("\\.1\\.[a-z0-9]+$"; ".1.ID")) else .container end'

# check_shape NAME SHAPE REASON
check_shape() {
  same "$1: shape and reason" "$(field '[.shape, .reason]')" "$(words "$2" "$3")"
}

# check_names NAME STACK PROJECT SERVICE CONTAINER NODE PROJECTDIR IMAGE. NODE is name:role or empty.
check_names() {
  local node=null
  [ -z "$6" ] || node="$(jq -cn --arg name "${6%:*}" --arg role "${6#*:}" '{name: $name, role: $role}')"
  same "$1: the names" "$(field "{stack, project, service, container: (${CONTAINER}), node, projectDir, image}")" \
    "$(jq -cn --arg stack "$2" --arg project "$3" --arg service "$4" --arg container "$5" --argjson node "${node}" \
      --arg projectDir "$7" --arg image "$8" '$ARGS.named')"
}

# check_capability NAME VERDICT CODE...
check_capability() {
  local name="$1" verdict="$2"
  shift 2
  same "${name}: capability" "$(field '{verdict: .capability.verdict, reasons: [.capability.reasons[].code]}')" \
    "$(jq -cn --arg verdict "${verdict}" --argjson reasons "$(words "$@")" '$ARGS.named')"
}

# check_steps NAME BLOCK KIND...: the block and the kinds in order, the version and the digest in
# every command that names the image.
check_steps() {
  local name="$1" block="$2"
  shift 2
  same "${name}: block and steps" "$(field '{block: .manual.block, steps: [.manual.steps[].kind], noCommand}')" \
    "$(jq -cn --arg block "${block}" --argjson steps "$(words "$@")" --arg noCommand "" '$ARGS.named')"
  same "${name}: the version offered" "$(field .manual.version)" "\"${VERSION}\""
  if jq -e --arg ref "${REF}" --arg digest "${DIGEST}" '
      ([.manual.steps[] | select(.kind | IN("pull", "run", "edit_image", "service_update", "new_install", "image_ref"))
        | .command | contains($ref)] | length > 0 and all)
      and ([.manual.steps[].command | scan("sha256:[0-9a-f]{64}")] | all(. == $digest))' "${WORK}/install.json" >/dev/null; then
    pass "${name}: the registry's digest is in every command that names the image"
  else
    bad "${name}: the registry's digest is in every command that names the image" \
      "got $(field '[.manual.steps[].command | scan("ghcr[^ \\\\]*")]' | redact), want ${REF}"
  fi
}

# check_readiness NAME SOCKET NODE [SWARM]: SOCKET is yes where the server has one, no where it has none.
# SWARM is yes for a service or a stack on a manager, whose readiness has the swarm check as well.
check_readiness() {
  local socket pulled swarm='[]'
  if [ "${4:-}" = yes ]; then
    swarm='[{"id":"swarm","state":"passed","reason":"","path":"","node":"","command":""}]'
  fi
  if [ "$2" = yes ]; then
    socket='{"id":"socket","state":"passed","reason":"","path":"","node":"","command":""}'
    pulled="$(jq -cn --arg node "$3" --arg command "docker pull ${REF}" \
      '{id: "pulled", state: "failed", reason: "not_pulled", path: "", node: $node, command: $command}')"
  else
    socket="$(jq -cn --arg path "${SOCKET}" \
      '{id: "socket", state: "failed", reason: "socket_missing", path: $path, node: "", command: ""}')"
    pulled='{"id":"pulled","state":"unknown","reason":"engine_no_answer","path":"","node":"","command":""}'
  fi
  same "$1: readiness" \
    "$(jq -c '{target: .target.version, checks: [.checks[] | select(.id != "idle") | {id, state, reason, path, node, command}]}' "${WORK}/readiness.json")" \
    "$(jq -cn --arg target "${VERSION}" --argjson socket "${socket}" --argjson swarm "${swarm}" \
      --argjson pulled "${pulled}" \
      '{target: $target, checks: ([$socket] + $swarm + [
        {id: "space", state: "passed", reason: "", path: "", node: "", command: ""},
        {id: "verified", state: "passed", reason: "", path: "", node: "", command: ""},
        $pulled])}')"
  same "$1: readiness has the capability of the install" "$(jq -c .capability "${WORK}/readiness.json")" \
    "$(field .capability.verdict)"
}

# check_reading NAME: ten reads of both routes change nothing on the nodes or in the swarm (D-29).
check_reading() {
  local i
  snapshot "${WORK}/read.before"
  for i in $(seq 1 10); do
    if ! read_routes; then
      bad "$1: reading changes nothing" "read ${i} failed with HTTP ${HTTP_CODE}"
      return 0
    fi
  done
  snapshot "${WORK}/read.after"
  if cmp -s "${WORK}/read.before" "${WORK}/read.after"; then
    pass "$1: reading changes nothing (ten reads of both routes)"
  else
    bad "$1: reading changes nothing" "$(diff "${WORK}/read.before" "${WORK}/read.after" | grep '^[<>]' | head -n 6 | tr '\n' ' ')"
  fi
}

# ---- running the steps of an answer ----

step_command() { jq -r --arg kind "$1" '.manual.steps[] | select(.kind == $kind) | .command' "${WORK}/install.json"; }

# run_on NAME KIND COMMAND runs one step's command in a shell of the manager, and says when it fails.
run_on() {
  if on "${M1}" sh -c "cd ${ON_NODE} && $3" >"${WORK}/step.out" 2>&1; then
    pass "$1: step $2"
    return 0
  fi
  bad "$1: step $2" "$(tail -n 3 "${WORK}/step.out" | redact | tr '\n' ' ')"
  return 1
}

# run_backup NAME: the passphrase goes on standard input.
run_backup() {
  local command
  command="$(step_command backup)"
  on "${M1}" rm -f "${ON_NODE}/tierplan-backup.tierplan"
  if printf '%s\n' "${BACKUP_PW}" | on_in "${M1}" sh -c "cd ${ON_NODE} && ${command}" >"${WORK}/step.out" 2>&1; then
    pass "$1: step backup"
  else
    bad "$1: step backup" "$(tail -n 3 "${WORK}/step.out" | redact | tr '\n' ' ')"
    return 1
  fi
  if on "${M1}" test -s "${ON_NODE}/tierplan-backup.tierplan"; then
    pass "$1: the backup file is not empty"
  else
    bad "$1: the backup file is not empty"
    return 1
  fi
}

# with_next COMMAND prints the command with the pinned reference replaced by the local image. It
# fails unless the reference is there exactly once.
with_next() {
  local rest="${1//"${REF}"/}"
  [ $((${#1} - ${#rest})) -eq ${#REF} ] || return 1
  printf '%s' "${1//"${REF}"/"${NEXT_TAG}"}"
}

# The parts of a container and of a service that a new one has to keep.
CONTAINER_KEEPS='.[0] | {mounts: ([.Mounts[] | {Type, Name, Source, Destination, RW}] | sort_by(.Destination)),
  ports: .HostConfig.PortBindings, restart: .HostConfig.RestartPolicy, network: .HostConfig.NetworkMode}'
SERVICE_KEEPS='.[0].Spec | {mounts: .TaskTemplate.ContainerSpec.Mounts, restart: .TaskTemplate.RestartPolicy,
  ports: .EndpointSpec.Ports, constraints: .TaskTemplate.Placement.Constraints, replicas: .Mode}'
container_keeps() { ndocker "${M1}" inspect "$1" | jq -cS "${CONTAINER_KEEPS}"; }

# check_replaced NAME WHAT CERT: the new container runs the new image, answers, and has the data.
check_replaced() {
  local c image
  if ! server_up "${M1}" "$2"; then
    bad "$1: the new server answers" "no /healthz within 120 seconds"
    server_warnings "${M1}" "$2"
    return 1
  fi
  pass "$1: the new server answers"
  c="$(cid "${M1}" "$2")"
  image="$(ndocker "${M1}" inspect -f '{{.Config.Image}} {{.Image}}' "${c}")"
  if [ "${image}" = "${NEXT_TAG} ${NEXT_ID}" ]; then
    pass "$1: the new container runs the new image"
  else
    bad "$1: the new container runs the new image" "got ${image}"
  fi
  if cmp -s "$3" "${WORK}/server.crt" && sign_in; then
    pass "$1: the data carried over (same certificate, the same account signs in)"
  else
    bad "$1: the data carried over"
  fi
}

steps_docker_run() {
  local name="docker run" c run script before before_image old kind
  c="$(cid "${M1}" "${PREFIX}run")"
  before="$(container_keeps "${c}")"
  before_image="$(ndocker "${M1}" inspect -f '{{.Image}}' "${c}")"
  cp "${WORK}/server.crt" "${WORK}/old.crt"
  run_backup "${name}" || return 0
  for kind in stop restart_off rename; do
    run_on "${name}" "${kind}" "$(step_command "${kind}")" || return 0
  done
  if ! run="$(with_next "$(step_command run)")"; then
    bad "${name}: step run" "the pinned reference is not in it exactly once"
    return 0
  fi
  # What the answer lists as missing is added as a person would: each value is typed into the
  # variable the command asks for, and the line that stops the shell is then deleted.
  script="SET_SHAPE_CANARY='${CANARY}'
$(grep -v 'COMPLETE_THIS_COMMAND' <<<"${run}")"
  if printf '%s\n' "${script}" | on_in "${M1}" sh -e -s >"${WORK}/step.out" 2>&1; then
    pass "${name}: step run"
  else
    bad "${name}: step run" "$(tail -n 3 "${WORK}/step.out" | redact | tr '\n' ' ')"
    return 0
  fi
  run_on "${name}" logs "$(step_command logs)" || return 0
  check_replaced "${name}" "${PREFIX}run" "${WORK}/old.crt" || return 0
  same "${name}: the same mounts, ports, restart policy and network" \
    "$(container_keeps "${PREFIX}run")" "${before}"
  if [ "$(ndocker "${M1}" inspect -f '{{range .Config.Env}}{{println .}}{{end}}' "${PREFIX}run" | grep -cFx "SHAPE_CANARY=${CANARY}")" = 1 ]; then
    pass "${name}: the new container has the value that was typed"
  else
    bad "${name}: the new container has the value that was typed"
  fi
  old="$(ndocker "${M1}" inspect -f '{{.State.Running}} {{.HostConfig.RestartPolicy.Name}} {{.Image}}' "${PREFIX}run-${RUNNING}" 2>/dev/null || true)"
  if [ "${old}" = "false no ${before_image}" ]; then
    pass "${name}: the old container is still there, stopped, renamed, with restart policy no"
  else
    bad "${name}: the old container is still there, stopped, renamed, with restart policy no" "got ${old:-nothing}"
  fi
}

steps_compose() {
  local name=compose file line before
  before="$(container_keeps "${PREFIX}compose")"
  cp "${WORK}/server.crt" "${WORK}/old.crt"
  run_backup "${name}" || return 0
  # The file the step names gets the step's own image line, in the place of the old one.
  file="$(jq -r '.manual.steps[] | select(.kind == "edit_image") | .files[0]' "${WORK}/install.json")"
  if ! line="$(with_next "$(step_command edit_image)")" \
    || ! on "${M1}" sed -i "s|^\( *\)image: .*|\1${line}|" "${file}" \
    || [ "$(on "${M1}" grep -cE "^ *image: ${NEXT_TAG}\$" "${file}")" != 1 ]; then
    bad "${name}: step edit_image" "the image line of ${file} could not be set"
    return 0
  fi
  pass "${name}: step edit_image"
  run_on "${name}" compose_up "$(step_command compose_up)" || return 0
  run_on "${name}" logs "$(step_command logs)" || return 0
  check_replaced "${name}" "${PREFIX}compose" "${WORK}/old.crt" || return 0
  same "${name}: the same mounts, ports, restart policy and network" \
    "$(container_keeps "${PREFIX}compose")" "${before}"
  # Compose recreated the one container: nothing is left beside it.
  if [ "$(ndocker "${M1}" ps -aq --filter "name=${PREFIX}" | wc -l)" = 1 ]; then
    pass "${name}: no other container is left"
  else
    bad "${name}: no other container is left"
  fi
}

steps_service() {
  local name="service" service="${PREFIX}svc" update before before_task
  before="$(ndocker "${M1}" service inspect "${service}" | jq -cS "${SERVICE_KEEPS}")"
  before_task="$(container_keeps "$(cid "${M1}" "svc:${service}")" | jq -cS '{mounts, ports, restart}')"
  cp "${WORK}/server.crt" "${WORK}/old.crt"
  run_backup "${name}" || return 0
  if ! update="$(with_next "$(step_command service_update)")"; then
    bad "${name}: step service_update" "the pinned reference is not in it exactly once"
    return 0
  fi
  # --no-resolve-image is the one change to the command: swarm would ask a registry for the
  # digest of a local image.
  update="${update/#docker service update /docker service update --no-resolve-image }"
  run_on "${name}" service_update "timeout 300 ${update}" || return 0
  run_on "${name}" logs "$(step_command logs)" || return 0
  check_replaced "${name}" "svc:${service}" "${WORK}/old.crt" || return 0
  same "${name}: the same mounts, ports, restart policy, constraint and replicas" \
    "$(ndocker "${M1}" service inspect "${service}" | jq -cS "${SERVICE_KEEPS}")" "${before}"
  same "${name}: the new task has the same mounts and ports" \
    "$(container_keeps "$(cid "${M1}" "svc:${service}")" | jq -cS '{mounts, ports, restart}')" "${before_task}"
}

# ---- the installs ----

# volume NAME makes a data volume with the label. docker run -v would make one without it, and the
# clean-up removes only what has the label.
volume() { ndocker "${M1}" volume create --label "${LABEL}" "$1" >/dev/null; }

# finish NAME removes one install before the next one starts.
finish() {
  remove_installs || bad "$1: removed again"
}

on "${M1}" mkdir -p "${ON_NODE}" "${COMPOSE_DIR}"

# ---- docker run, as in the README ----

install_docker_run() {
  local name="docker run"
  volume "${PREFIX}run-data"
  ndocker "${M1}" run -d --name "${PREFIX}run" --label "${LABEL}" --restart unless-stopped \
    -p 7480:7480 \
    -v "${PREFIX}run-data:/data" \
    -v "${SOCKET}:${SOCKET}" \
    -v /proc/1/net/route:/host/route:ro \
    -e "SHAPE_CANARY=${CANARY}" \
    "${BASE_TAG}" >/dev/null || { bad "${name}: starts"; return 0; }
  start "${name}" "${M1}" "${PREFIX}run" || return 0
  check_shape "${name}" docker_run ""
  check_names "${name}" "" "" "" "${PREFIX}run" "" "" "${BASE_TAG}"
  check_capability "${name}" yes
  check_steps "${name}" update backup pull stop restart_off rename run logs
  check_readiness "${name}" yes ""
  same "${name}: the variable is named as missing" "$(field '[.manual.missingEnv, .manual.missingOptions]')" \
    '[["SHAPE_CANARY"],[]]'
  ndocker "${M1}" logs "${PREFIX}run" >"${WORK}/server.log" 2>&1 || true
  if [ -s "${WORK}/server.log" ] \
    && ! grep -qF -- "${CANARY}" "${WORK}/install.json" "${WORK}/readiness.json" "${WORK}/server.log"; then
    pass "${name}: the variable's value is in no answer and in no log"
  else
    bad "${name}: the variable's value is in no answer and in no log"
  fi
  check_reading "${name}"
  steps_docker_run
}

# ---- compose, in a folder whose name has a space ----

install_compose() {
  local name=compose
  on_in "${M1}" sh -c "cat >'${COMPOSE_DIR}/compose.yaml'" <<EOF
services:
  tierplan:
    image: ${BASE_TAG}
    container_name: ${PREFIX}compose
    restart: unless-stopped
    ports:
      - "7480:7480"
    volumes:
      - tierplan-data:/data
      - ${SOCKET}:${SOCKET}
      - /proc/1/net/route:/host/route:ro
    labels:
      ${LABEL_KEY}: "${OWNER}"
networks:
  default:
    labels:
      ${LABEL_KEY}: "${OWNER}"
volumes:
  tierplan-data:
    labels:
      ${LABEL_KEY}: "${OWNER}"
EOF
  on "${M1}" sh -c "cd '${COMPOSE_DIR}' && docker compose up -d" >/dev/null 2>&1 || { bad "${name}: starts"; return 0; }
  # Compose takes the folder's name for the project, without the space.
  local project="${PREFIX}composedir"
  start "${name}" "${M1}" "${PREFIX}compose" || return 0
  check_shape "${name}" compose ""
  check_names "${name}" "" "${project}" tierplan "${PREFIX}compose" "" "${COMPOSE_DIR}" "${BASE_TAG}"
  check_capability "${name}" yes
  check_steps "${name}" update backup edit_image compose_pull compose_up logs
  check_readiness "${name}" yes ""
  same "${name}: the file and the service to edit" \
    "$(field '[.manual.fileService, (.manual.steps[] | select(.kind == "edit_image") | .files)]')" \
    "$(jq -cn --arg file "${COMPOSE_DIR}/compose.yaml" '["tierplan", [$file]]')"
  check_reading "${name}"
  steps_compose
}

# ---- a swarm service made by hand ----

# service NAME NODE makes a service of one replica, pinned to NODE by its host name.
service() {
  ndocker "${M1}" service create --quiet --no-resolve-image --name "$1" --replicas 1 \
    --constraint "node.hostname==$2" \
    --publish mode=host,target=7480,published=7480 \
    --mount "type=volume,src=$1-data,dst=/data,volume-label=${LABEL}" \
    --mount "type=bind,src=${SOCKET},dst=${SOCKET}" \
    --label "${LABEL}" --container-label "${LABEL}" \
    "${BASE_TAG}" >/dev/null 2>&1
}

install_service() {
  local name="service"
  service "${PREFIX}svc" "${M1}" || { bad "${name}: starts"; return 0; }
  start "${name}" "${M1}" "svc:${PREFIX}svc" || return 0
  check_shape "${name}" swarm_service ""
  check_names "${name}" "" "" "${PREFIX}svc" "${PREFIX}svc.1.ID" "${M1}:manager" "" "${BASE_TAG}"
  check_capability "${name}" yes
  check_steps "${name}" update backup service_update logs
  check_readiness "${name}" yes "${M1}" yes
  check_reading "${name}"
  steps_service
}

# ---- the stack of docs/install-in-swarm.md ----

install_stack() {
  local name=stack stack="${PREFIX}stack"
  awk '/^## The stack file/ {s=1} s && /^```yaml$/ {y=1; next} y && /^```$/ {exit} y' docs/install-in-swarm.md \
    | sed "s|image: ${REPOSITORY}:[0-9.]*\$|image: ${BASE_TAG}|; s|NODE-HOSTNAME|${M1}|" >"${WORK}/stack.yml"
  if ! grep -q "image: ${BASE_TAG}\$" "${WORK}/stack.yml" || ! grep -q "node.hostname == ${M1}\$" "${WORK}/stack.yml"; then
    bad "${name}: the stack file of docs/install-in-swarm.md has an image and a node to replace"
    return 0
  fi
  on_in "${M1}" sh -c "cat >${ON_NODE}/tierplan.yml" <"${WORK}/stack.yml"
  # A second file that adds the label and nothing else.
  on_in "${M1}" sh -c "cat >${ON_NODE}/labels.yml" <<EOF
services:
  tierplan:
    labels:
      ${LABEL_KEY}: "${OWNER}"
    deploy:
      labels:
        ${LABEL_KEY}: "${OWNER}"
networks:
  default:
    labels:
      ${LABEL_KEY}: "${OWNER}"
volumes:
  tierplan-data:
    labels:
      ${LABEL_KEY}: "${OWNER}"
EOF
  ndocker "${M1}" stack deploy --resolve-image never -c "${ON_NODE}/tierplan.yml" -c "${ON_NODE}/labels.yml" "${stack}" \
    >/dev/null 2>&1 || { bad "${name}: deploys"; return 0; }
  start "${name}" "${M1}" "svc:${stack}_tierplan" || return 0
  check_shape "${name}" swarm_stack ""
  check_names "${name}" "${stack}" "" "${stack}_tierplan" "${stack}_tierplan.1.ID" "${M1}:manager" "" "${BASE_TAG}"
  check_capability "${name}" yes
  check_steps "${name}" update backup edit_image stack_deploy logs
  check_readiness "${name}" yes "${M1}" yes
  check_reading "${name}"
}

# ---- a service on the worker ----

install_worker() {
  local name=worker
  service "${PREFIX}worker" "${W1}" || { bad "${name}: starts"; return 0; }
  start "${name}" "${W1}" "svc:${PREFIX}worker" || return 0
  check_shape "${name}" swarm_service ""
  check_names "${name}" "" "" "${PREFIX}worker" "${PREFIX}worker.1.ID" "${W1}:worker" "" "${BASE_TAG}"
  check_capability "${name}" no swarm_worker
  check_steps "${name}" update backup service_update logs
  check_readiness "${name}" yes "${W1}"
  check_reading "${name}"
}

# ---- docker run without the socket ----

install_no_socket() {
  local name="no socket"
  volume "${PREFIX}nosock-data"
  ndocker "${M1}" run -d --name "${PREFIX}nosock" --label "${LABEL}" --restart unless-stopped \
    -p 7480:7480 -v "${PREFIX}nosock-data:/data" -v /proc/1/net/route:/host/route:ro \
    "${BASE_TAG}" >/dev/null || { bad "${name}: starts"; return 0; }
  start "${name}" "${M1}" "${PREFIX}nosock" || return 0
  check_shape "${name}" unmanaged no_socket
  check_names "${name}" "" "" "" "" "" "" ""
  check_capability "${name}" no unmanaged
  check_steps "${name}" image_only image_ref
  check_readiness "${name}" no ""
  check_reading "${name}"
}

# ---- docker run in the network of another container ----

install_network_of_another() {
  local name="network of another container"
  # The other container holds the network and the published port. It is a second TierPlan that
  # listens elsewhere, so that no other image is needed.
  volume "${PREFIX}netns-holder-data"
  volume "${PREFIX}netns-data"
  ndocker "${M1}" run -d --name "${PREFIX}netns-holder" --label "${LABEL}" -p 7480:7480 \
    -e TIERPLAN_LISTEN=:7481 -e TIERPLAN_RELEASE_CHECK=off -v "${PREFIX}netns-holder-data:/data" \
    "${BASE_TAG}" >/dev/null || { bad "${name}: the other container starts"; return 0; }
  ndocker "${M1}" run -d --name "${PREFIX}netns" --label "${LABEL}" --network "container:${PREFIX}netns-holder" \
    -v "${PREFIX}netns-data:/data" -v "${SOCKET}:${SOCKET}" \
    "${BASE_TAG}" >/dev/null || { bad "${name}: starts"; return 0; }
  start "${name}" "${M1}" "${PREFIX}netns" || return 0
  check_shape "${name}" unmanaged container_unknown
  check_names "${name}" "" "" "" "" "" "" ""
  check_capability "${name}" no unmanaged
  check_steps "${name}" image_only image_ref
  check_readiness "${name}" yes ""
  check_reading "${name}"
}

# ---- docker run with --rm and /data on tmpfs ----

install_rm_tmpfs() {
  local name="--rm and tmpfs"
  ndocker "${M1}" run -d --rm --tmpfs /data --name "${PREFIX}rm" --label "${LABEL}" \
    -p 7480:7480 -v "${SOCKET}:${SOCKET}" \
    "${BASE_TAG}" >/dev/null || { bad "${name}: starts"; return 0; }
  start "${name}" "${M1}" "${PREFIX}rm" || return 0
  check_shape "${name}" docker_run ""
  check_names "${name}" "" "" "" "${PREFIX}rm" "" "" "${BASE_TAG}"
  check_capability "${name}" no auto_remove data_tmpfs
  check_steps "${name}" fresh_install backup new_install restore
  check_readiness "${name}" yes ""
  check_reading "${name}"
}

for install in docker_run compose service stack worker no_socket network_of_another rm_tmpfs; do
  echo "---- ${install} ----"
  "install_${install}"
  finish "${install}"
done

# ---- nothing is left, and nothing else changed ----

remove_all
snapshot "${WORK}/swarm.after"
if cmp -s "${WORK}/swarm.before" "${WORK}/swarm.after"; then
  pass "the containers, images, volumes, services and nodes are as before the run"
else
  bad "the dev swarm is as before the run" "$(diff "${WORK}/swarm.before" "${WORK}/swarm.after" | grep '^[<>]' | head -n 6 | tr '\n' ' ')"
fi
if [ "$(others)" = "${OTHERS_BEFORE}" ]; then
  pass "the other services are unchanged: $(awk 'NF == 4 {printf "%s %s, ", $1, $3}' <<<"${OTHERS_BEFORE}" | sed 's/, $//')"
else
  bad "the other services are unchanged"
fi

[ "${FAILURES}" -eq 0 ] || { echo "INSTALL SHAPE SMOKE FAIL: ${FAILURES} checks failed" >&2; exit 1; }
echo "INSTALL SHAPE SMOKE PASS"
