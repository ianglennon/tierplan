#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# SPDX-FileCopyrightText: 2026 The TierPlan Authors
#
# Runs the agent image (`make agent-image` builds tierplan-agent:dev) with the
# hardening flags the install commands use, and checks what a unit test cannot:
# the process runs as UID and GID 1000 in the Docker socket's group with no
# capability left, no-new-privileges is set even where the platform cannot ask
# for it (a swarm service), the state directory is writable by that user, a
# root-only token file was readable before the drop, and the token is in no log.
# It also checks that the image carries LICENSE and NOTICE at /licenses/tierplan/
# and the label org.opencontainers.image.licenses Apache-2.0
# (scripts/image-licence-files.sh).
# In each run it asks the image's health check (D-41), which must work under those
# flags: it fails until the state volume records this image's own version, never on
# the record of another, and then the engine reports the container healthy.
#
# Two runs:
#   standalone  token in the environment, --security-opt no-new-privileges
#   swarm-like  token in a root-owned 0400 file (as a Docker secret), and NO
#               --security-opt, so no-new-privileges can only come from the agent
#
# The agent has no server to talk to, so a listener on the host accepts its
# connection and never answers; the agent waits in the dial and stays up while
# its process is inspected. It dials wss:// (the agent refuses plain ws:// to
# anything but loopback, and every install serves TLS), so what arrives at the
# listener is a TLS ClientHello that is never answered. The listener binds a kernel-assigned port and the agent
# uses the host network, so no fixed port is involved. Environment: IMAGE (default
# tierplan-agent:dev). Needs Docker, python3 and tar. Removes every container, volume
# and process it creates; they carry the label tierplan.ci.owner=$TIERPLAN_CI_OWNER
# (local-<pid> when unset) so `make ci-clean` removes what a cancelled CI job left (D-23).
set -euo pipefail

cd "$(dirname "$0")/.."

IMAGE="${IMAGE:-tierplan-agent:dev}"
docker image inspect "${IMAGE}" >/dev/null 2>&1 \
  || { echo "AGENT IMAGE SMOKE FAIL: ${IMAGE} not found; run make agent-image first" >&2; exit 1; }

SOCKET=/var/run/docker.sock
[ -S "${SOCKET}" ] || { echo "AGENT IMAGE SMOKE FAIL: ${SOCKET} is not a socket" >&2; exit 1; }
SOCKET_GID="$(stat -c %g "${SOCKET}")"

NAME="tierplan-agent-smoke-$$"
OWNER_LABEL="tierplan.ci.owner=${TIERPLAN_CI_OWNER:-local-$$}"
WORK="$(mktemp -d)"
HOLDER_PID=""
VOLUMES=()
CONTAINERS=()

cleanup() {
  local c v
  # -v: the image declares a volume, so a box that mounts nothing there gets an
  # anonymous one.
  for c in "${CONTAINERS[@]}"; do docker rm -f -v "${c}" >/dev/null 2>&1 || true; done
  for v in "${VOLUMES[@]}"; do docker volume rm -f "${v}" >/dev/null 2>&1 || true; done
  [ -z "${HOLDER_PID}" ] || kill "${HOLDER_PID}" >/dev/null 2>&1 || true
  rm -rf "${WORK}"
}
trap cleanup EXIT

fail() {
  echo "AGENT IMAGE SMOKE FAIL: $1" >&2
  if [ -n "${CURRENT:-}" ]; then docker logs "${CURRENT}" 2>&1 | tail -n 40 >&2 || true; fi
  exit 1
}

# The image itself: no USER line, so it starts as root (the distroless root
# variant reports an empty user or 0) and the binary drops by itself.
user="$(docker image inspect -f '{{.Config.User}}' "${IMAGE}")"
[ -z "${user}" ] || [ "${user}" = 0 ] || [ "${user}" = root ] || fail "the image sets USER '${user}'; the binary must start as root to read a root-only secret and drop itself"

# A listener that accepts TCP connections and holds them: the TLS ClientHello
# the agent sends is never answered.
python3 - "${WORK}/port" "${WORK}/accepted" <<'PY' &
import socket, sys
s = socket.socket()
s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
s.bind(("127.0.0.1", 0))
s.listen(8)
open(sys.argv[1], "w").write(str(s.getsockname()[1]))
held = []
while True:
    c, _ = s.accept()
    held.append(c)
    open(sys.argv[2], "a").write("x")
PY
HOLDER_PID=$!
for _ in $(seq 1 50); do [ -s "${WORK}/port" ] && break; sleep 0.1; done
[ -s "${WORK}/port" ] || fail "the listener did not start"
PORT="$(cat "${WORK}/port")"
URL="wss://127.0.0.1:${PORT}/agent/connect"

# status_field PID FIELD prints the whole value line of /proc/PID/status.
status_field() { awk -v f="$2:" '$1 == f { $1 = ""; sub(/^ /, ""); print }' "/proc/$1/status"; }

# health CONTAINER prints what the engine says of its health check.
health() { docker inspect -f '{{if .State.Health}}{{.State.Health.Status}}{{end}}' "$1"; }

# prove LABEL VOLUME VERSION writes VERSION into the state volume as the agent
# records a version that connected: owned by UID 1000, mode 0600. The image has no
# shell, so a throw-away container that is never started takes the file: docker
# cp -a gives it to that container's user.
prove() {
  local box="${NAME}-$1-proofbox" vol="$2" listing
  CONTAINERS+=("${box}")
  docker create --name "${box}" --label "${OWNER_LABEL}" --user 1000:1000 -v "${vol}:/var/lib/tierplan-agent" "${IMAGE}" >/dev/null
  printf '%s\n' "$3" >"${WORK}/connected-version"
  tar -C "${WORK}" --owner=1000 --group=1000 --numeric-owner --mode=0600 -cf - connected-version \
    | docker cp -a - "${box}:/var/lib/tierplan-agent/" || fail "$1: could not write the version into the state volume"
  listing="$(docker cp "${box}:/var/lib/tierplan-agent" - | tar --numeric-owner -tvf -)"
  printf '%s\n' "${listing}" | awk '$6 ~ /\/connected-version$/ { found = 1; if ($2 != "1000/1000" || $1 != "-rw-------") bad = 1 } END { exit !(found && !bad) }' \
    || fail "$1: the version file is not owned by 1000/1000 with mode 0600:
${listing}"
  docker rm -f "${box}" >/dev/null
}

# The line the health check prints when the version is not on record.
UNPROVEN="tierplan-agent: this version has not connected to TierPlan from this host yet"

# check_health LABEL CONTAINER VOLUME runs the health check in the running agent's
# container, so under its flags, as the engine does.
check_health() {
  local label="$1" cname="$2" vol="$3" version out status
  local check=(docker exec "${cname}" /usr/local/bin/tierplan-agent healthcheck)
  version="$(docker exec "${cname}" /usr/local/bin/tierplan-agent --version)"

  status=0; out="$("${check[@]}" 2>&1)" || status=$?
  [ "${status}" = 1 ] && [ "${out}" = "${UNPROVEN}" ] \
    || fail "${label}: with no version on record the health check exited ${status} and said '${out}'"
  [ "$(health "${cname}")" != healthy ] || fail "${label}: healthy before any version had connected"

  prove "${label}" "${vol}" "${version}-another"
  status=0; out="$("${check[@]}" 2>&1)" || status=$?
  [ "${status}" = 1 ] && [ "${out}" = "${UNPROVEN}" ] \
    || fail "${label}: with another version on record the health check exited ${status} and said '${out}'"

  prove "${label}" "${vol}" "${version}"
  out="$("${check[@]}" 2>&1)" || fail "${label}: with its own version on record the health check failed: ${out}"
  for _ in $(seq 1 150); do
    [ "$(health "${cname}")" = healthy ] && return
    sleep 0.2
  done
  fail "${label}: the engine reports '$(health "${cname}")', not healthy, 30s after the version was on record: $(docker inspect -f '{{json .State.Health}}' "${cname}")"
}

# run_case LABEL TOKEN EXTRA_DOCKER_ARGS... starts the agent, waits until it has
# dialled the listener, checks it and removes it. The state volume is new each
# time, which is the A16 claim: an empty named volume inherits the image's owner.
run_case() {
  local label="$1" token="$2"; shift 2
  local cname="${NAME}-${label}" vol="${NAME}-${label}-state"
  CURRENT="${cname}"
  CONTAINERS+=("${cname}")
  VOLUMES+=("${vol}")
  : >"${WORK}/accepted"

  docker volume create --label "${OWNER_LABEL}" "${vol}" >/dev/null
  docker run -d --name "${cname}" --label "${OWNER_LABEL}" \
    --network host \
    --read-only --cap-drop ALL --cap-add SETUID --cap-add SETGID \
    -v "${SOCKET}:${SOCKET}" \
    -v "${vol}:/var/lib/tierplan-agent" \
    -e "TIERPLAN_AGENT_URL=${URL}" \
    "$@" \
    "${IMAGE}" >/dev/null || fail "${label}: docker run failed"

  for _ in $(seq 1 100); do
    [ -s "${WORK}/accepted" ] && break
    [ "$(docker inspect -f '{{.State.Running}}' "${cname}")" = "true" ] || fail "${label}: the agent exited while starting"
    sleep 0.2
  done
  [ -s "${WORK}/accepted" ] || fail "${label}: the agent never dialled the listener"

  local pid
  pid="$(docker inspect -f '{{.State.Pid}}' "${cname}")"
  [ "${pid}" != 0 ] || fail "${label}: no process id"

  # 1. UID and GID 1000 in the real, effective, saved and file-system ids.
  [ "$(status_field "${pid}" Uid)" = "1000 1000 1000 1000" ] || fail "${label}: Uid is '$(status_field "${pid}" Uid)', want 1000 in all four"
  [ "$(status_field "${pid}" Gid)" = "1000 1000 1000 1000" ] || fail "${label}: Gid is '$(status_field "${pid}" Gid)', want 1000 in all four"

  # 2. Only the Docker socket's group is added, and the capabilities are gone.
  [ "$(status_field "${pid}" Groups)" = "${SOCKET_GID}" ] || fail "${label}: supplementary groups are '$(status_field "${pid}" Groups)', want only ${SOCKET_GID}"
  [ "$(status_field "${pid}" CapEff)" = "0000000000000000" ] || fail "${label}: CapEff is '$(status_field "${pid}" CapEff)', want none after the drop"

  # 3. no-new-privileges, set by the agent itself (RESEARCH A9).
  [ "$(status_field "${pid}" NoNewPrivs)" = "1" ] || fail "${label}: NoNewPrivs is '$(status_field "${pid}" NoNewPrivs)', want 1"

  # 4. The dropped user wrote the start marker in the state volume, and the
  # volume belongs to 1000 (docker cp shows owners as uid/gid).
  local listing
  listing="$(docker cp "${cname}:/var/lib/tierplan-agent" - | tar -tvf -)"
  printf '%s\n' "${listing}" | awk '$6 ~ /\/started$/ { found = 1; if ($2 != "1000/1000") bad = 1 } END { exit !(found && !bad) }' \
    || fail "${label}: no start marker owned by 1000/1000 in the state volume:
${listing}"
  printf '%s\n' "${listing}" | awk '$6 ~ /^tierplan-agent\/$/ { found = 1; if ($2 != "1000/1000" || $1 !~ /^drwx------/) bad = 1 } END { exit !(found && !bad) }' \
    || fail "${label}: the state directory is not 1000/1000 mode 0700:
${listing}"

  # 5. The log names the server's host and carries no token, and the engine
  # answered over the socket (the agent warns when GET /info fails).
  local logs
  logs="$(docker logs "${cname}" 2>&1)"
  printf '%s' "${logs}" | grep -q 'starting tierplan-agent' || fail "${label}: no start line in the log"
  printf '%s' "${logs}" | grep -q "server=127.0.0.1:${PORT}" || fail "${label}: the start line does not name the server host"
  printf '%s' "${logs}" | grep -q 'uid=1000' || fail "${label}: the start line does not report uid=1000"
  printf '%s' "${logs}" | grep -q 'token_present=true' || fail "${label}: the agent did not find its token"
  if printf '%s' "${logs}" | grep -qF -- "${token}"; then fail "${label}: the token is in the log"; fi
  if printf '%s' "${logs}" | grep -q 'did not answer GET /info'; then fail "${label}: the dropped user cannot reach the Docker socket"; fi

  # 6. The image's health check, under the same flags.
  check_health "${label}" "${cname}" "${vol}"

  echo "agent runs as UID 1000 (${label}): groups ${SOCKET_GID}, no capabilities, no-new-privileges, state volume writable, token not logged, health check passes only for its own version"
  docker rm -f "${cname}" >/dev/null
  CURRENT=""
}

# --- standalone: token in the environment, the engine asked for no-new-privileges.
TOKEN_ENV="tpjt_smoke_ENVSECRET_$$"
run_case standalone "${TOKEN_ENV}" \
  --security-opt no-new-privileges \
  -e "TIERPLAN_AGENT_JOIN_TOKEN=${TOKEN_ENV}"

# --- swarm-like: the token is a root-owned 0400 file on a volume (a Docker
# secret is mounted that way), and the engine is NOT asked for no-new-privileges.
TOKEN_FILE="tpjt_smoke_FILESECRET_$$"
SECVOL="${NAME}-secret"
SECBOX="${NAME}-secretbox"
VOLUMES+=("${SECVOL}")
CONTAINERS+=("${SECBOX}")
docker volume create --label "${OWNER_LABEL}" "${SECVOL}" >/dev/null
docker create --name "${SECBOX}" --label "${OWNER_LABEL}" -v "${SECVOL}:/run/secrets" "${IMAGE}" >/dev/null
printf '%s\n' "${TOKEN_FILE}" >"${WORK}/tierplan-agent-token"
tar -C "${WORK}" --owner=0 --group=0 --mode=0400 -cf - tierplan-agent-token | docker cp - "${SECBOX}:/run/secrets/" \
  || fail "could not place the secret file"
docker cp "${SECBOX}:/run/secrets" - | tar -tvf - | awk '$6 ~ /tierplan-agent-token$/ { found = 1; if ($2 != "0/0" || $1 != "-r--------") bad = 1 } END { exit !(found && !bad) }' \
  || fail "the secret file is not root-owned 0400"
docker rm -f -v "${SECBOX}" >/dev/null

run_case swarm-like "${TOKEN_FILE}" \
  -v "${SECVOL}:/run/secrets:ro" \
  -e TIERPLAN_AGENT_JOIN_TOKEN_FILE=/run/secrets/tierplan-agent-token

# The licence files and label, through the helper every image smoke shares.
scripts/image-licence-files.sh "${IMAGE}" "Apache-2.0" \
  || fail "the image does not carry TierPlan's LICENSE and NOTICE at /licenses/tierplan/ with the label Apache-2.0"

echo "AGENT IMAGE SMOKE OK (${IMAGE}): the agent runs as UID 1000 under both install styles"
