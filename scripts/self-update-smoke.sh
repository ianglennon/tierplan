#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# SPDX-FileCopyrightText: 2026 The TierPlan Authors
#
# A helper from the old image puts the new version in the place of a running TierPlan, on a real
# engine (SELF-05, SELF-08; D-20, D-23, D-26, D-31, D-38). The engine is one privileged
# docker:29-dind container that this script starts and removes, so a mistake costs nothing. Both
# images are builds of this tree, loaded with docker save and docker load; no registry is used.
#
# v0.5.0 runs as docker run starts it: a restart policy, a published port, a volume, the socket and
# its group, a label and a variable of its own. The setup is finished over the API. Nothing in the
# product starts a helper yet, so the script writes plan.json and starts the helper container as a
# server will. Then it waits for result.json and checks what is left.
#
# One PASS or FAIL line per check, "SELF-UPDATE SMOKE PASS" as the last line, else "SELF-UPDATE
# SMOKE FAIL" and exit 1. The engine has the name tierplan-selfupdate-<pid> and the label
# tierplan.ci.owner, publishes on the loopback address only, and is removed with its volumes on
# exit. No password, setup token or variable's value is printed.
#
# Run it with `make self-update-smoke`, which builds the two images. It needs Docker, curl, jq and
# openssl.
#
# Environment: OLD_IMAGE and NEW_IMAGE (local tags of builds stamped v0.5.0 and v0.5.1, required),
# TIERPLAN_CI_OWNER (the label's value).
set -euo pipefail

cd "$(dirname "$0")/.."

OLD_IMAGE="${OLD_IMAGE:-}"
NEW_IMAGE="${NEW_IMAGE:-}"
OLD_VERSION=v0.5.0
NEW_VERSION=v0.5.1
OWNER="${TIERPLAN_CI_OWNER:-local-$$}"
LABEL="tierplan.ci.owner=${OWNER}"
ENGINE="tierplan-selfupdate-$$"
ENGINE_IMAGE=docker:29-dind
SOCKET=/var/run/docker.sock
NAME=tierplan
VOLUME=tierplan-data
USER_LABEL=com.example.smoke
# The name TierPlan's own certificate always has. curl connects it to the engine's published port.
PUBLIC=https://localhost:7480
# How long the helper has to end the update. The soak alone is 30 seconds.
DEADLINE=300

refuse() {
  echo "FAIL: $*"
  echo "SELF-UPDATE SMOKE FAIL"
  exit 1
}

for tool in curl jq openssl; do
  command -v "${tool}" >/dev/null || refuse "${tool} is required"
done
[ -n "${OLD_IMAGE}" ] && [ -n "${NEW_IMAGE}" ] || refuse "set OLD_IMAGE and NEW_IMAGE; run make self-update-smoke"
for image in "${OLD_IMAGE}" "${NEW_IMAGE}"; do
  docker image inspect "${image}" >/dev/null 2>&1 || refuse "the image ${image} is not built; run make self-update-smoke"
done

umask 077
WORK="$(mktemp -d)"
FAILURES=0
PORT=""
FOLLOWER=""

pass() { echo "PASS: $*"; }
bad() {
  echo "FAIL: $1${2:+ ($2)}"
  FAILURES=$((FAILURES + 1))
}
# check NAME COMMAND...: PASS when the command succeeds.
check() {
  local name="$1"
  shift
  if "$@"; then pass "${name}"; else bad "${name}"; fi
}

cleanup() {
  [ -z "${FOLLOWER}" ] || kill "${FOLLOWER}" >/dev/null 2>&1 || true
  docker rm -f -v "${ENGINE}" >/dev/null 2>&1 || true
  rm -rf "${WORK}"
}
trap cleanup EXIT
trap 'exit 130' INT TERM

ADMIN_PW="$(openssl rand -hex 16)"
VALUE="value-$(openssl rand -hex 12)"

# redact hides what was made above in anything that is printed, and every line that speaks of a token.
redact() {
  sed -e "s/${ADMIN_PW}/<password>/g" -e "s/${VALUE}/<value>/g" | grep -vi token || true
}

eng() { docker exec "${ENGINE}" "$@" </dev/null; }
eng_in() { docker exec -i "${ENGINE}" "$@"; } # for a command that reads standard input
edocker() { eng docker "$@"; }

# logs prints what helps to see why the update did not end well.
logs() {
  echo "--- the helper's log" >&2
  [ ! -f "${WORK}/helper.log" ] || tail -n 30 "${WORK}/helper.log" | redact >&2
  echo "--- the containers" >&2
  edocker ps -a --format '{{.Names}} {{.Image}} {{.Status}}' >&2 || true
  echo "--- the server's warnings" >&2
  edocker logs "${NAME}" 2>&1 | grep -E 'WARN|ERROR' | tail -n 15 | redact >&2 || true
}

# ---- the engine ----

docker run --rm --label "${LABEL}" "${OLD_IMAGE}" version | grep -q "^${OLD_VERSION}" \
  || refuse "${OLD_IMAGE} is not a build of ${OLD_VERSION}"
docker run --rm --label "${LABEL}" "${NEW_IMAGE}" version | grep -q "^${NEW_VERSION}" \
  || refuse "${NEW_IMAGE} is not a build of ${NEW_VERSION}"

docker run -d --privileged --name "${ENGINE}" --hostname selfupdate-engine --label "${LABEL}" \
  -e DOCKER_TLS_CERTDIR= -p 127.0.0.1::7480 "${ENGINE_IMAGE}" >/dev/null \
  || refuse "the throwaway engine could not be started"
up=""
for _ in $(seq 1 90); do
  if edocker info >/dev/null 2>&1; then
    up=yes
    break
  fi
  sleep 1
done
[ -n "${up}" ] || refuse "the throwaway engine's Docker did not answer within 90 seconds"
PORT="$(docker port "${ENGINE}" 7480/tcp | sed -n '1s/.*://p')"
docker save "${OLD_IMAGE}" "${NEW_IMAGE}" | eng_in docker load >/dev/null || refuse "could not load the images into the engine"
OLD_ID="$(edocker image inspect -f '{{.Id}}' "${OLD_IMAGE}")"
NEW_ID="$(edocker image inspect -f '{{.Id}}' "${NEW_IMAGE}")"
[ "${OLD_ID}" != "${NEW_ID}" ] || refuse "the two images are the same"
GID="$(eng stat -c %g "${SOCKET}")"
pass "engine up, both images loaded"

# ---- the server, as docker run starts it ----

edocker run -d --name "${NAME}" --restart unless-stopped -p 7480:7480 -v "${VOLUME}:/data" \
  -v "${SOCKET}:${SOCKET}" --group-add "${GID}" --label "${USER_LABEL}=${VALUE}" -e "SMOKE_VARIABLE=${VALUE}" \
  "${OLD_IMAGE}" >/dev/null || refuse "TierPlan ${OLD_VERSION} could not be started"

tcurl() { curl --cacert "${WORK}/server.crt" --connect-to "localhost:7480:127.0.0.1:${PORT}" --max-time 30 "$@"; }

# server_up waits until the server answers over its own certificate, which is read through the
# process's own view of its files.
server_up() {
  local pid _
  for _ in $(seq 1 120); do
    pid="$(edocker inspect -f '{{.State.Pid}}' "${NAME}" 2>/dev/null || echo 0)"
    if [ "${pid:-0}" -gt 0 ] && eng cat "/proc/${pid}/root/data/tls/server.crt" >"${WORK}/server.crt" 2>/dev/null \
      && tcurl -sSf -o /dev/null "${PUBLIC}/healthz" 2>/dev/null; then
      return 0
    fi
    sleep 1
  done
  return 1
}
server_up || { logs; refuse "TierPlan ${OLD_VERSION} did not answer within 120 seconds"; }

token=""
for _ in $(seq 1 60); do
  token="$(edocker exec "${NAME}" tierplan setup-token 2>/dev/null)" && [ -n "${token}" ] && break
  sleep 1
done
[ -n "${token}" ] || refuse "there is no setup token"
code="$(T="${token}" P="${ADMIN_PW}" jq -cn --arg url "${PUBLIC}" \
  '{token: env.T, username: "admin", password: env.P, instanceName: "Self-update smoke", publicUrl: $url}' \
  | tcurl -sS -o "${WORK}/setup.json" -w '%{http_code}' -c "${WORK}/jar" -H 'Content-Type: application/json' \
    -H "Origin: ${PUBLIC}" --data-binary @- "${PUBLIC}/api/setup/complete")" || code=curl-failed
[ "${code}" = 200 ] || { logs; refuse "the setup could not be completed (${code})"; }
pass "TierPlan ${OLD_VERSION} runs and is set up"

# ---- the plan and the helper, as a server will write and start them ----

MOUNT="$(edocker volume inspect -f '{{.Mountpoint}}' "${VOLUME}")"
FOLDER="${MOUNT}/selfupdate"
UPDATE_ID="$(cat /proc/sys/kernel/random/uuid)"
JOB_ID="$(cat /proc/sys/kernel/random/uuid)"
CONTAINER_ID="$(edocker inspect -f '{{.Id}}' "${NAME}")"
HELPER="tierplan-update-helper-${UPDATE_ID}"

jq -cn \
  --arg update "${UPDATE_ID}" --arg job "${JOB_ID}" --arg now "$(date -u +%Y-%m-%dT%H:%M:%SZ)" \
  --arg stamp "$(date -u +%Y%m%dT%H%M%SZ)" \
  --arg old_version "${OLD_VERSION}" --arg old_image "${OLD_IMAGE}" --arg old_id "${OLD_ID}" \
  --arg new_version "${NEW_VERSION}" --arg new_image "${NEW_IMAGE}" --arg new_id "${NEW_ID}" \
  --arg container "${CONTAINER_ID}" --arg name "${NAME}" --arg socket "${SOCKET}" \
  '{v: 1, updateId: $update, createdAt: $now,
    from: {version: $old_version, image: $old_image, imageId: $old_id, digest: ""},
    to: {version: $new_version, image: $new_image, imageId: $new_id, digest: ""},
    server: {containerId: $container, name: $name, restartPolicy: {name: "unless-stopped", maximumRetryCount: 0},
      stopTimeoutSeconds: 60, dataDir: "/data", socketPath: $socket, networks: [{name: "bridge", macAddress: ""}]},
    snapshot: ("preupdate-" + $old_version + "-" + $stamp + ".db"), databaseBytes: 0,
    readyLimitSeconds: 180, soakSeconds: 30, jobId: $job, actor: {id: "smoke", name: "admin"}}' >"${WORK}/plan.json"
# The variables are the engine's shell's.
# shellcheck disable=SC2016
eng_in sh -c 'set -e; umask 077; mkdir -p "$1"; cat >"$1/.plan"; mv "$1/.plan" "$1/plan.json"; chown -R 1000:1000 "$1"' \
  sh "${FOLDER}" <"${WORK}/plan.json" || refuse "the plan could not be written"

# What D-20 gives the helper: the old image, the socket and the data mount, no network, a read-only
# root, no capability and no health check.
edocker run -d --name "${HELPER}" --user 1000:1000 --group-add "${GID}" --network none --read-only \
  --cap-drop ALL --security-opt no-new-privileges --no-healthcheck --restart unless-stopped \
  --label tierplan.role=update-helper --label tierplan.keep=true \
  -e "DOCKER_HOST=unix://${SOCKET}" -e TIERPLAN_DATA_DIR=/data \
  -v "${SOCKET}:${SOCKET}" -v "${VOLUME}:/data" \
  "${OLD_ID}" update-helper >/dev/null || refuse "the helper could not be started"
docker exec "${ENGINE}" docker logs -f "${HELPER}" >"${WORK}/helper.log" 2>&1 </dev/null &
FOLLOWER=$!
pass "plan written, helper started from the image of ${OLD_VERSION}"

# ---- the update ----

result=""
for i in $(seq 1 "${DEADLINE}"); do
  if result="$(eng cat "${FOLDER}/result.json" 2>/dev/null)" && [ -n "${result}" ]; then
    break
  fi
  # A helper that is gone or keeps failing before it wrote a result will not write one.
  if ((i > 15)) && ! edocker inspect "${HELPER}" >/dev/null 2>&1; then
    result="$(eng cat "${FOLDER}/result.json" 2>/dev/null || true)"
    break
  fi
  sleep 1
done
[ -n "${result}" ] || { logs; refuse "there is no result.json within ${DEADLINE} seconds"; }

# The helper removes the old container and then itself.
for _ in $(seq 1 60); do
  [ -z "$(edocker ps -a -q --filter label=tierplan.role=update-helper)" ] && break
  sleep 1
done

says() { jq -e --arg u "${UPDATE_ID}" --arg f "${OLD_VERSION}" --arg t "${NEW_VERSION}" "$1" >/dev/null <<<"$2"; }
if says '.updateId == $u and .outcome == "updated" and .by == "helper" and .from.version == $f and .to.version == $t' "${result}"; then
  pass "result.json says updated, by the helper"
else
  bad "result.json says updated, by the helper" "$(jq -c '{outcome, step, reason}' <<<"${result}" 2>/dev/null)"
  logs
fi
ready="$(eng cat "${FOLDER}/ready.json" 2>/dev/null || true)"
check "ready.json is of this update and ${NEW_VERSION}" says '.updateId == $u and .version == $t' "${ready:-null}"

doc="$(edocker inspect "${NAME}" 2>/dev/null | jq -c '.[0]' || echo null)"
is() { jq -e --arg id "${NEW_ID}" --arg v "${VALUE}" --arg label "${USER_LABEL}" --arg volume "${VOLUME}" "$1" >/dev/null <<<"${doc}"; }
check "the container named ${NAME} is a new one of the new image" \
  is '.Image == $id and .Id != "'"${CONTAINER_ID}"'"'
check "it runs and was not restarted" is '.State.Running and (.State.Restarting | not) and .RestartCount == 0'
version="$(edocker exec "${NAME}" /usr/local/bin/tierplan version 2>/dev/null || true)"
check "it is ${NEW_VERSION}" grep -q "^${NEW_VERSION}" <<<"${version}"
check "the same volume is at /data" is '[.Mounts[] | select(.Destination == "/data") | .Name] == [$volume]'
check "the label is there" is '.Config.Labels[$label] == $v'
check "the variable is there" is '.Config.Env | index("SMOKE_VARIABLE=" + $v) != null'
check "the restart policy is the user's" is '.HostConfig.RestartPolicy.Name == "unless-stopped"'

if server_up && tcurl -sSf "${PUBLIC}/api/version" 2>/dev/null | jq -e --arg v "${NEW_VERSION}" '.version | startswith($v)' >/dev/null; then
  pass "the published port answers as ${NEW_VERSION}"
else
  bad "the published port answers as ${NEW_VERSION}"
fi

left="$(edocker ps -a --format '{{.Names}}')"
if [ "${left}" = "${NAME}" ]; then
  pass "no other container of TierPlan and no helper is left"
else
  bad "no other container of TierPlan and no helper is left" "$(tr '\n' ' ' <<<"${left}")"
fi

# A session of its own, so that the check says nothing of whether the old one survived.
rm -f "${WORK}/jar"
code="$(P="${ADMIN_PW}" jq -cn '{username: "admin", password: env.P}' \
  | tcurl -sS -o /dev/null -w '%{http_code}' -c "${WORK}/jar" -H 'Content-Type: application/json' \
    -H "Origin: ${PUBLIC}" --data-binary @- "${PUBLIC}/api/auth/login")" || code=curl-failed
state=null
if [ "${code}" = 200 ]; then
  state="$(tcurl -sSf -b "${WORK}/jar" "${PUBLIC}/api/settings/self-update" 2>/dev/null || echo null)"
fi
check "the state route says updated" \
  says '.last.updateId == $u and .last.outcome == "updated" and .last.from == $f and .last.to == $t' "${state}"

if [ "${FAILURES}" -gt 0 ]; then
  logs
  echo "SELF-UPDATE SMOKE FAIL"
  exit 1
fi
echo "SELF-UPDATE SMOKE PASS"
