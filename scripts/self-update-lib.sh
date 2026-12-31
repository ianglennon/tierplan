# shellcheck shell=bash
# SPDX-License-Identifier: Apache-2.0
# SPDX-FileCopyrightText: 2026 The TierPlan Authors
#
# What scripts/self-update-smoke.sh, scripts/self-update-route-smoke.sh and
# scripts/self-update-shapes-smoke.sh share (52-21, 52-28, 53-24): a throwaway docker:NN-dind engine, the requests of a signed-in admin, the rows that have to outlive an
# update and what is compared before and after it. It is read with "." from a script that has set
# "set -euo pipefail"; it makes nothing by itself.
#
# Every Docker call goes through DOCKER, and everything in the engine through "docker exec ENGINE".
# No password and no session cookie is on a command line or in the output, also not when a check
# fails.

SOCKET=/var/run/docker.sock
NAME=tierplan
VOLUME=tierplan-data
FAULT_SCHEMA=99999
HELPER_FILTER=label=tierplan.role=update-helper
# The name TierPlan's own certificate always has. curl connects it to the engine's published port.
PUBLIC=https://localhost:7480
# The network with the chosen MAC address and a label of a person, where a script makes them.
FRONT=tp-front
USER_LABEL=com.example.smoke

ENGINE=""
ENGINE_KIND=""
SCENARIO=""
FAILURES=0
SCENARIO_FAILURES=0
WORK=""
PORT=""
# The address that the engine's port 7480 is reached at.
SERVER_HOST=127.0.0.1
FOLLOWER=""
ADMIN_PW=""
VALUE=""
CSRF=""
CODE=""
ENV_ID=""
JOB=""
JOB_STATE=""
# make_rows returns 1 with what failed in ROWS_FAILED.
ROWS_FAILED=""
# The data volume's folder on the engine and the update folder in it.
MOUNT=""
FOLDER=""

# ---- the tally ----

pass() { echo "PASS: ${ENGINE_KIND:+${ENGINE_KIND} }${SCENARIO:+${SCENARIO}: }$*"; }

# bad NAME [DETAIL] prints a FAIL line that names the engine and the scenario, and counts it.
bad() {
  echo "FAIL ${ENGINE_KIND:-setup}${SCENARIO:+ ${SCENARIO}}: $1${2:+ ($2)}"
  FAILURES=$((FAILURES + 1))
  SCENARIO_FAILURES=$((SCENARIO_FAILURES + 1))
}

# check NAME COMMAND...: PASS when the command succeeds.
check() {
  local name="$1"
  shift
  if "$@"; then pass "${name}"; else bad "${name}"; fi
}

# ---- the clean-up ----

host_lists() {
  "${DOCKER}" ps -a -q --no-trunc | sort
  "${DOCKER}" volume ls -q | sort
  "${DOCKER}" network ls -q --no-trunc | sort
}

stop_follower() {
  [ -z "${FOLLOWER}" ] || kill "${FOLLOWER}" >/dev/null 2>&1 || true
  FOLLOWER=""
}

# A node of the dev swarm is the maintainer's and is never removed, also where ENGINE names one.
engine_remove() {
  stop_follower
  [[ "${ENGINE}" != tierplan-dev-* ]] || ENGINE=""
  [ -z "${ENGINE}" ] || "${DOCKER}" rm -f -v "${ENGINE}" >/dev/null 2>&1 || true
  ENGINE=""
}

# redact hides what the script made of its own in anything that is kept, and every line that speaks of
# a token. The patterns come through a pipe: the password is on no command line.
redact() {
  sed -f <(printf 's/%s/<password>/g\ns/%s/<value>/g\n' "${ADMIN_PW}" "${VALUE}") | grep -vi token || true
}

# ---- the engine ----

eng() { "${DOCKER}" exec "${ENGINE}" "$@" </dev/null; }

eng_in() { "${DOCKER}" exec -i "${ENGINE}" "$@"; } # for a command that reads standard input

edocker() { eng docker "$@"; }

engine_wait() {
  local _
  for _ in $(seq 1 90); do
    edocker info >/dev/null 2>&1 && return 0
    sleep 1
  done
  return 1
}

read_port() { PORT="$("${DOCKER}" port "${ENGINE}" 7480/tcp | sed -n '1s/.*://p')"; }

# ---- requests ----

tcurl() { curl --cacert "${WORK}/server.crt" --connect-to "localhost:7480:${SERVER_HOST}:${PORT}" --max-time 30 "$@"; }

# server_up waits until the server answers over its own certificate, which is read through the
# process's own view of its files.
server_up() {
  local name="${1:-${NAME}}" pid _
  rm -f "${WORK}/server.crt"
  for _ in $(seq 1 120); do
    pid="$(edocker inspect -f '{{.State.Pid}}' "${name}" 2>/dev/null || echo 0)"
    if [ "${pid:-0}" -gt 0 ] && eng cat "/proc/${pid}/root/data/tls/server.crt" >"${WORK}/server.crt" 2>/dev/null \
      && tcurl -sSf -o /dev/null "${PUBLIC}/healthz" 2>/dev/null; then
      return 0
    fi
    sleep 1
  done
  return 1
}

# api METHOD PATH [BODY] sends the session's cookie, CSRF token and Origin. The status is in CODE and
# the answer in ${WORK}/api.out, with its headers in ${WORK}/answer-headers. Neither the body, which can hold the password, nor the session is on a
# command line: the body goes on standard input, the cookie and the token come from files.
api() {
  local body="${3:-}"
  rm -f "${WORK}/api.out" "${WORK}/answer-headers"
  request_headers >"${WORK}/request-headers"
  CODE="$(tcurl -sS -o "${WORK}/api.out" -w '%{http_code}' -X "$1" -b "${WORK}/jar" -c "${WORK}/jar" \
    -H @"${WORK}/request-headers" -D "${WORK}/answer-headers" \
    ${body:+-H "Content-Type: application/json" --data-binary @-} "${PUBLIC}$2" <<<"${body}" 2>/dev/null)" || CODE=curl-failed
}

# request_headers prints what a change of a session carries besides the cookie.
request_headers() {
  echo "Origin: ${PUBLIC}"
  [ -z "${CSRF}" ] || echo "X-CSRF-Token: ${CSRF}"
}

answer() { jq -r "$1" "${WORK}/api.out" 2>/dev/null || true; }

sign_in() {
  rm -f "${WORK}/jar"
  CSRF=""
  local body
  body="$(P="${ADMIN_PW}" jq -cn '{username: "admin", password: env.P}')"
  api POST /api/auth/login "${body}"
  [ "${CODE}" = 200 ] || return 1
  CSRF="$(answer .csrfToken)"
  [ -n "${CSRF}" ] && [ "${CSRF}" != null ]
}

# set_up NAME finishes the setup of the server in the container NAME.
set_up() {
  local token="" body code _
  rm -f "${WORK}/jar"
  for _ in $(seq 1 60); do
    token="$(edocker exec "$1" tierplan setup-token 2>/dev/null)" && [ -n "${token}" ] && break
    sleep 1
  done
  [ -n "${token}" ] || return 1
  body="$(T="${token}" P="${ADMIN_PW}" jq -cn --arg url "${PUBLIC}" \
    '{token: env.T, username: "admin", password: env.P, instanceName: "Self-update smoke", publicUrl: $url}')"
  code="$(tcurl -sS -o /dev/null -w '%{http_code}' -H 'Content-Type: application/json' -H "Origin: ${PUBLIC}" \
    --data-binary @- "${PUBLIC}/api/setup/complete" <<<"${body}")" || code=curl-failed
  [ "${code}" = 200 ] && sign_in
}

capable() {
  api GET /api/settings/install
  [ "${CODE}" = 200 ] && [ "$(answer .capability.verdict)" = "$1" ] && return 0
  echo "  status ${CODE}, capability $(answer '.capability | tojson' | cut -c1-600), kind $(answer .kind)"
  return 1
}

# ---- the rows from before ----

make_rows() {
  local state="" _
  # The engine of the server's own host is added by the person.
  api POST /api/environments '{"kind":"local","name":"this-host"}'
  [ "${CODE}" = 201 ] || { ROWS_FAILED="the environment: ${CODE} $(answer '.type // .title')"; return 1; }
  api GET /api/environments
  ENV_ID="$(answer '.items[0].id')"
  [ "${CODE}" = 200 ] && [ -n "${ENV_ID}" ] && [ "${ENV_ID}" != null ] \
    || { ROWS_FAILED="no environment: ${CODE}"; return 1; }
  # A new environment is offline until TierPlan has reached its engine, which takes a moment on a slow disk.
  for _ in $(seq 1 30); do
    api POST "/api/env/${ENV_ID}/stacks" '{"name":"kept-stack","compose":"services:\n  web:\n    image: nginx:alpine\n"}'
    [ "${CODE}" = 503 ] && [[ "$(answer .type)" == *environment_offline ]] || break
    sleep 1
  done
  [ "${CODE}" = 201 ] || { ROWS_FAILED="the stack: ${CODE} $(answer '.type // .title')"; return 1; }
  # A pull that cannot work makes a job without reaching any registry.
  api POST "/api/env/${ENV_ID}/images/pull" '{"ref":"localhost:1/none:latest"}'
  JOB="$(answer .jobId)"
  [ -n "${JOB}" ] && [ "${JOB}" != null ] || { ROWS_FAILED="the job: ${CODE} $(answer '.type // .title')"; return 1; }
  for _ in $(seq 1 60); do
    api GET "/api/jobs/${JOB}"
    state="$(answer .state)"
    case "${state}" in
      "" | null | running) sleep 1 ;;
      *)
        JOB_STATE="${state}"
        return 0
        ;;
    esac
  done
  ROWS_FAILED="the job did not end: ${CODE} ${state}"
  return 1
}

has_stack() {
  api GET "/api/env/${ENV_ID}/stacks"
  [ "${CODE}" = 200 ] && jq -e --arg n "$1" 'any(.items[]; .name == $n)' "${WORK}/api.out" >/dev/null
}

has_job() {
  api GET "/api/jobs/${JOB}"
  [ "${CODE}" = 200 ] && [ "$(answer .state)" = "${JOB_STATE}" ]
}

accepts_a_change() {
  api POST "/api/env/${ENV_ID}/stacks" '{"name":"after-update","compose":"services:\n  web:\n    image: nginx:alpine\n"}'
  [ "${CODE}" = 201 ] && has_stack after-update
}

# ---- what is compared ----

inspect() { edocker inspect "$1" 2>/dev/null | jq -c '.[0]' || echo null; }

# Docker below 25 does not keep a chosen MAC address when a container is made again.
keeps_mac() { [ "${ENGINE_KIND}" != 24 ]; }

# settings prints what a person chose about the container, from its inspect on standard input. Of the
# MAC addresses only the chosen one is taken, and only where the engine keeps it.
settings() {
  jq -S --arg front "${FRONT}" --argjson mac "$(keeps_mac && echo true || echo false)" '
    . as $c | {
      name: .Name,
      environment: (.Config.Env | sort),
      labels: .Config.Labels,
      healthCheck: .Config.Healthcheck,
      command: [.Config.Entrypoint, .Config.Cmd, .Config.User],
      restartPolicy: .HostConfig.RestartPolicy,
      memory: .HostConfig.Memory,
      ports: .HostConfig.PortBindings,
      groups: .HostConfig.GroupAdd,
      userNamespace: .HostConfig.UsernsMode,
      privileges: [.HostConfig.Privileged, .HostConfig.CapAdd, .HostConfig.CapDrop, .HostConfig.SecurityOpt],
      mounts: ([.Mounts[] | [.Destination, .Type, (.Name // .Source), .RW]] | sort),
      networks: ([.NetworkSettings.Networks | to_entries[] | {
          name: .key,
          address: .value.IPAMConfig.IPv4Address,
          aliases: (((.value.Aliases // []) - [$c.Id[0:12]]) | sort),
          mac: (if $mac and .key == $front then .value.MacAddress else null end)
        }] | sort_by(.name))
    }'
}

# same_settings NAME compares the container NAME with what was taken before, and names what differs.
same_settings() {
  inspect "$1" | settings >"${WORK}/after.json" || return 1
  local differ
  # It runs inside check's "if", where set -e is off: a comparison that fails has to say so itself.
  differ="$(jq -rn --slurpfile a "${WORK}/before.json" --slurpfile b "${WORK}/after.json" \
    '[($a[0] | keys[]) | select($a[0][.] != $b[0][.])] | join(" ")')" || return 1
  [ -z "${differ}" ] || {
    echo "  differs: ${differ}"
    return 1
  }
}

# database prints the schema version and how many tables the fault made, of a copy of the database of
# the stopped server.
database() {
  local copy="${WORK}/db"
  rm -rf "${copy}"
  mkdir "${copy}"
  eng cat "${MOUNT}/tierplan.db" >"${copy}/tierplan.db" || return 1
  if eng test -s "${MOUNT}/tierplan.db-wal"; then
    eng cat "${MOUNT}/tierplan.db-wal" >"${copy}/tierplan.db-wal" || return 1
  fi
  python3 -I -c '
import sqlite3, sys
db = sqlite3.connect(sys.argv[1])
version = db.execute("SELECT MAX(version_id) FROM goose_db_version WHERE is_applied = 1").fetchone()[0]
tables = db.execute("SELECT COUNT(*) FROM sqlite_master WHERE name = ?", ("selfupdate_test_fault",)).fetchone()[0]
print(version, tables)
' "${copy}/tierplan.db"
}

database_is() {
  local now
  edocker stop -t 60 "${NAME}" >/dev/null || return 1
  now="$(database)" || return 1
  [ "${now}" = "$1" ] || {
    echo "  schema version and tables of the fault: ${now}, want $1"
    return 1
  }
}

# ---- after an update ----

runs_unrestarted() {
  jq -e '.State.Running and (.State.Restarting | not) and .RestartCount == 0' <<<"$1" >/dev/null
}

data_mounted() {
  jq -e --arg v "${VOLUME}" '[.Mounts[] | select(.Destination == "/data") | .Name] == [$v]' <<<"$1" >/dev/null
}

is_version() {
  local said
  said="$(edocker exec "${NAME}" /usr/local/bin/tierplan version 2>/dev/null)" && [[ "${said}" == "$1"* ]]
}

port_answers_as() {
  server_up && tcurl -sSf "${PUBLIC}/api/version" 2>/dev/null | jq -e --arg v "$1" '.version | startswith($v)' >/dev/null
}

# holds_no_more waits for the server to accept changes again. It looks for the result once a second,
# and until it has seen it every answer says that an update runs and a sign-in is refused.
holds_no_more() {
  local _
  server_up || return 1
  for _ in $(seq 1 60); do
    if tcurl -sSf -D "${WORK}/headers" -o /dev/null "${PUBLIC}/healthz" 2>/dev/null \
      && ! grep -qi '^X-TierPlan-Updating:' "${WORK}/headers"; then
      return 0
    fi
    sleep 1
  done
  return 1
}

# ---- the throwaway engine ----

# engine_run IMAGE [DOCKERD ARG...] starts the engine ENGINE from IMAGE, with its port 7480 on the
# loopback address of the host. /run is in memory, as on a host: after a kill no PID file is left to
# keep Docker from starting again (the image removes docker's own, not containerd's).
engine_run() {
  "${DOCKER}" run -d --privileged --tmpfs /run:exec --name "${ENGINE}" --hostname selfupdate-engine --label "${LABEL}" \
    -e DOCKER_TLS_CERTDIR= -p 127.0.0.1::7480 "$@" >/dev/null
}

# follow_log CONTAINER FILE appends what the container in the engine writes to FILE, until it is gone.
# stop_follower ends the last one.
follow_log() {
  "${DOCKER}" exec "${ENGINE}" docker logs -f "$1" >>"$2" 2>&1 </dev/null &
  FOLLOWER=$!
}

# ---- one update through the start route ----
#
# What scripts/self-update-route-smoke.sh and scripts/self-update-shapes-smoke.sh share (53-24): the
# registry that answers as ghcr.io, the releases of a test build, the requests of an update and what
# is looked at after it. A script that uses them declares the arrays ID and DIGEST and sets
# REPOSITORY. CERT_DIR and RELEASES_DIR are folders of the engine, HELPER_LOG_FLAGS the flags of
# "docker logs" for the helper's log, and WATCH_READ the read that is sent during an update, by
# default the stacks of the environment ENV_ID.
CERT_DIR=/certs
RELEASES_DIR=/selfupdatetest
HELPER_LOG_FLAGS=-f
DOWNLOAD_JOB=""
CONFIRMATION=""
UPDATE_ID=""
UPDATE_JOB=""
OLD_CONTAINER=""
HELPER=""
RESULT=""
# What watch_update counted.
REFUSED=0
ACCEPTED=0
AFTER_END=0

# engine_put FILE writes standard input to FILE in the engine, whole or not at all, readable by all.
engine_put() {
  # shellcheck disable=SC2016
  eng_in sh -c 'set -e; cat >"$1.tmp"; chmod 644 "$1.tmp"; mv "$1.tmp" "$1"' sh "$1"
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
  eng mkdir -p "${CERT_DIR}" /etc/docker/certs.d/ghcr.io "${RELEASES_DIR}" || return 1
  eng chmod 755 "${RELEASES_DIR}" || return 1
  engine_put /etc/docker/certs.d/ghcr.io/ca.crt <"${d}/ca.crt" || return 1
  engine_put "${CERT_DIR}/registry.crt" <"${d}/registry.crt" || return 1
  engine_put "${CERT_DIR}/registry.key" <"${d}/registry.key"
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
  engine_put "${RELEASES_DIR}/releases.json" <<<"${list}"
}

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

# post_start sends the start as the page does, with the confirmation of the last readiness answer.
post_start() {
  local body
  body="$(start_body "${ADMIN_PW}")"
  api POST /api/settings/self-update/start "${body}"
  [ "${CODE}" = 202 ] || { echo "  status ${CODE} $(answer '.type // .title') $(answer '.checks | tojson' | cut -c1-600)"; return 1; }
  UPDATE_ID="$(answer .updateId)"
  UPDATE_JOB="$(answer .jobId)"
  [ -n "${UPDATE_ID}" ] && [ "${UPDATE_ID}" != null ]
}

# start_update sends the start and takes what there was just before, of the container NAME.
start_update() {
  local running
  running="$(inspect "${NAME}")"
  OLD_CONTAINER="$(jq -r .Id <<<"${running}")"
  settings <<<"${running}" >"${WORK}/before.json" || return 1
  post_start
}

# follow_helper keeps the helper's log, from the moment its container is there.
follow_helper() {
  HELPER="tierplan-update-helper-${UPDATE_ID}"
  # shellcheck disable=SC2016
  "${DOCKER}" exec "${ENGINE}" sh -c 'i=0; until docker inspect "$1" >/dev/null 2>&1; do i=$((i+1)); [ $i -lt 600 ] || exit 0; sleep 0.1; done; exec docker logs $2 "$1"' \
    sh "${HELPER}" "${HELPER_LOG_FLAGS}" >>"${WORK}/helper.log" 2>&1 </dev/null &
  FOLLOWER=$!
}

held() { grep -qi '^X-TierPlan-Updating:' "${WORK}/answer-headers" 2>/dev/null; }

# has_result says whether the update folder holds the result of THIS update.
has_result() { eng grep -qF "${UPDATE_ID}" "${FOLDER}/result.json" 2>/dev/null; }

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
    api GET "${WATCH_READ:-/api/env/${ENV_ID}/stacks}"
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

result_is() {
  jq -e --arg u "${UPDATE_ID}" --arg o "$1" --arg r "$2" \
    '.updateId == $u and .outcome == $o and .by == "helper" and (.outcome == "updated" or ((.reason // "") | test($r)))' \
    <<<"${RESULT}" >/dev/null && return 0
  echo "  result $(jq -c '{outcome, by, step, reason}' <<<"${RESULT:-null}")"
  return 1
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

# bell_says OUTCOME: the bell tells once of this update. When the proxies and agents of an update that succeeded are
# done, which takes one pass where there are none, "rollout_finished" for GOOD_VERSION stands in the place of the item
# that says updated.
bell_says() {
  api GET /api/warnings
  [ "${CODE}" = 200 ] && jq -e --arg u "${UPDATE_ID}" --arg o "$1" --arg t "${GOOD_VERSION}" \
    '[.items[] | select((.id == "update_outcome" and .update.updateId == $u and .update.outcome == $o)
        or ($o == "updated" and .id == "rollout_finished" and .rollout.to == $t))] | length == 1' \
    "${WORK}/api.out" >/dev/null && return 0
  echo "  status ${CODE}, $(answer '[.items[] | {id, update, rollout}] | tojson' | cut -c1-600)"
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

# still_signed_in asks with the cookie from before the update, which sign_in would replace.
still_signed_in() {
  api GET /api/me
  [ "${CODE}" = 200 ] && return 0
  echo "  status ${CODE} $(answer '.type // .title')"
  return 1
}

# ---- the dev swarm ----
#
# What scripts/self-update-shapes-smoke.sh and scripts/rollout-smoke.sh share (54-30). A script that
# uses them sets M1, NODES, PREFIX and LABEL_KEY, and ENGINE is the first manager.

ndocker() { local n="$1"; shift; "${DOCKER}" exec "${n}" docker "$@" </dev/null; }

# node_sh runs the script given on the node, in the folder of the run.
node_sh() { eng sh -c "$1"; }

# unlabelled prints what has the prefix and not the label: docker's list by name, less the same list
# by name and label.
unlabelled() {
  local where="$1" all labelled
  shift
  local -a run=("${DOCKER}")
  [ "${where}" = host ] || run=(ndocker "${where}")
  all="$("${run[@]}" "$@" | sort)"
  labelled="$("${run[@]}" "$@" --filter "label=${LABEL_KEY}" | sort)"
  comm -23 <(printf '%s\n' "${all}") <(printf '%s\n' "${labelled}") | sed '/^$/d'
}

# others is what is not this script's in the swarm: the services, with the number of each change.
others() {
  local ids
  ndocker "${M1}" service ls --format '{{.Name}} {{.Mode}} {{.Replicas}} {{.Image}}' | { grep -v "^${PREFIX}" || true; } | sort
  ids="$(ndocker "${M1}" service ls -q | tr '\n' ' ')"
  # shellcheck disable=SC2086
  [ -z "${ids}" ] || ndocker "${M1}" service inspect --format '{{.Spec.Name}} {{.Version.Index}}' ${ids} \
    | { grep -v "^${PREFIX}" || true; } | sort
}

# picture FILE writes what is on the dev swarm, without any column that counts time.
picture() {
  local n ids
  {
    for n in "${NODES[@]}"; do
      echo "== containers of ${n}"
      ndocker "${n}" ps -a --no-trunc --format '{{.ID}} {{.Names}} {{.Image}} {{.State}}' | sort
      echo "== images of ${n}"
      ndocker "${n}" images --no-trunc --digests --format '{{.Repository}} {{.Tag}} {{.Digest}} {{.ID}}' | sort
      echo "== volumes of ${n}"
      ndocker "${n}" volume ls --format '{{.Driver}} {{.Name}}' | sort
      echo "== networks of ${n}"
      ndocker "${n}" network ls --no-trunc --format '{{.ID}} {{.Name}}' | sort
    done
    echo "== services"
    ndocker "${M1}" service ls --format '{{.ID}} {{.Name}} {{.Mode}} {{.Replicas}} {{.Image}}' | sort
    ids="$(ndocker "${M1}" service ls -q | tr '\n' ' ')"
    # shellcheck disable=SC2086
    [ -z "${ids}" ] || ndocker "${M1}" service inspect --format '{{.ID}} {{.Version.Index}}' ${ids} | sort
    echo "== nodes"
    ndocker "${M1}" node ls --format '{{.ID}} {{.Hostname}} {{.Status}} {{.Availability}}' | sort
    echo "== secrets and configs"
    ndocker "${M1}" secret ls --format '{{.ID}} {{.Name}}' | sort
    ndocker "${M1}" config ls --format '{{.ID}} {{.Name}}' | sort
    echo "== hosts file of ${M1}"
    eng cat /etc/hosts
    echo "== certificate authorities and root's folder on ${M1}"
    eng sh -c 'find /etc/docker/certs.d 2>/dev/null | sort; ls -A /root | sort'
  } >"$1"
}

push() {
  local _
  for _ in $(seq 1 30); do
    edocker push "$1" >/dev/null 2>&1 && return 0
    sleep 1
  done
  return 1
}
