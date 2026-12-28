# shellcheck shell=bash
# SPDX-License-Identifier: Apache-2.0
# SPDX-FileCopyrightText: 2026 The TierPlan Authors
#
# What scripts/self-update-smoke.sh and scripts/self-update-route-smoke.sh share (52-21, 52-28): a
# throwaway docker:NN-dind engine, the requests of a signed-in admin, the rows that have to outlive an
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

engine_remove() {
  stop_follower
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

tcurl() { curl --cacert "${WORK}/server.crt" --connect-to "localhost:7480:127.0.0.1:${PORT}" --max-time 30 "$@"; }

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
