#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# SPDX-FileCopyrightText: 2026 The TierPlan Authors
#
# The update of the proxies, the virtual IP and the agents that follows an update of TierPlan, on a
# real swarm and a real standalone host (Phase 54, D-36). The server runs by docker run on the first
# manager of a dev swarm (scripts/dev-swarm.sh). The swarm is one environment, installed with the product's own command,
# with ingress (a global service, so on all four nodes) and a virtual IP; a throwaway engine with an
# agent and a proxy is the second environment. One install is updated up to four times in a row:
#
#   success  v0.5.0 to v0.5.1. The list names both environments. Nothing is touched while the new
#            server is on probation. Then the proxies one environment at a time, then the virtual IP,
#            then the agents, with the server restarted once in the agent stage. The page's route
#            says done, the audit log has the actions, every image is the new one, a route answers
#            through the virtual IP and the bell has its one entry.
#   proxy    v0.5.1 to v0.5.2, whose proxy never becomes ready. The rollout halts at the first
#            environment, its proxies are back on the version before and answer, no agent was
#            touched and the bell says stopped. A wrong password is refused. The good image is put
#            under the tag, Try again, and it is done.
#   agent    v0.5.2 to v0.5.3, whose agent runs and never connects. The first node only was changed,
#            the service rolled back by itself and all nodes are connected on the version before.
#            Skip and continue, the rest is done, and after two more rounds of the update loop the
#            skipped agents are still on their version.
#   end      v0.5.3 to v0.5.4 with the broken proxy again. It halts, the good image is put under the
#            tag, End, and the loops then bring every proxy and every agent to v0.5.4, the skipped
#            ones too (D-50).
#
# ROLLOUT_SCENARIOS takes scenarios from the front of that list, by default all four: each needs what
# the ones before it left behind.
#
# For the time of the run two registries on the dev swarm's network answer as ghcr.io, one for the
# four nodes and one for the throwaway engine, so that a broken image reaches the swarm only. Each
# engine gets their certificate authority under certs.d and the name in its hosts file, and both are
# put back at the end. A registered domain needs a DNS provider's answer, so a container answers as
# the provider's API for the server alone, which also has Let's Encrypt's names pointed at itself:
# nothing leaves for either. The route's certificate is one of the run's own authority, uploaded.
#
# One PASS or FAIL line per check. "PASS scenario NAME" only when all its checks passed. The last
# line is "ROLLOUT PASS", else "ROLLOUT FAIL" and exit 1. No password, session, join token or key is
# printed or put on a command line, and the output is searched for them at the end.
#
# What it makes itself has the prefix tierplan-p54-rollout- and the label tierplan.ci.owner; what the
# product installs for it is recorded on the first manager. All of it is removed on exit, also after
# an interrupt. It refuses to start, names what is in the way and changes nothing, when a node is not
# there, or a TierPlan agent, proxy or keepalived, a published port or an address that it needs is
# not its own. It never prunes. It holds the lock of self-update-shapes-smoke and
# install-shape-smoke, since all take port 7480 of the node. It asks the Docker of this machine only,
# and in it the four nodes of the dev swarm and its own containers.
#
# Run it with `make rollout-smoke`, which builds the images; they stay on this machine, so that a
# second run builds only what changed. It needs a dev swarm (scripts/dev-swarm.sh up), which
# DEV_SWARM_PREFIX and DEV_SWARM_SUBNET name when it is not the usual one, Docker with
# buildx, curl, jq, openssl and the images registry:2, nginx:alpine and docker:29-dind, which are
# pulled when they are not there. All four scenarios take about an hour and a half after the build.
# It is not part of CI.
#
# Environment: DEV_SWARM_PREFIX (the name in front of the swarm's nodes and network, default
# tierplan-dev), DEV_SWARM_SUBNET (that network's /24, default 172.31.250.0/24), SERVER_IMAGES,
# AGENT_IMAGES, INGRESS_IMAGES, KEEPALIVED_IMAGES (local repositories
# with the tags v0.5.0 to v0.5.4, the server built with the tag selfupdatetest; AGENT_IMAGES also has
# :mute, the agent of v0.5.3 that never connects, and INGRESS_IMAGES :broken-v0.5.2 and
# :broken-v0.5.4, the proxies that never become ready; required), ROLLOUT_SCENARIOS, ROLLOUT_VIP (the
# virtual IP, default .240 of the subnet), TIERPLAN_CI_OWNER (the label's value), ROLLOUT_LOG_DIR (when
# set, the logs of a failed scenario are kept there), SELF_UPDATE_DOCKER (the docker command, for the
# script's tests), INSTALL_SHAPE_LOCK (the lock file, default /tmp/tierplan-shape-smoke.lock).
set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/.."
# shellcheck source=scripts/self-update-lib.sh
. scripts/self-update-lib.sh

# A dev swarm is containers of this machine's Docker, whatever the shell is set to talk to.
unset DOCKER_HOST DOCKER_TLS_VERIFY DOCKER_CERT_PATH
export DOCKER_CONTEXT=default

DOCKER="${SELF_UPDATE_DOCKER:-docker}"
OWNER="${TIERPLAN_CI_OWNER:-local-$$}"
LABEL_KEY=tierplan.ci.owner
LABEL="${LABEL_KEY}=${OWNER}"
# What every image of a run is marked with. A container takes its image's labels, so this also finds
# every container of the run, those of the product included.
MARK=tierplan.p54
PREFIX=tierplan-p54-rollout-
# The swarm of the run, as scripts/dev-swarm.sh takes it: the same two settings name it there.
SWARM_PREFIX="${DEV_SWARM_PREFIX:-tierplan-dev}"
SUBNET="${DEV_SWARM_SUBNET:-172.31.250.0/24}"
M1="${SWARM_PREFIX}-m1"
NODES=("${M1}" "${SWARM_PREFIX}-m2" "${SWARM_PREFIX}-m3" "${SWARM_PREFIX}-w1")
SWARM_NETWORK="${SWARM_PREFIX}-swarm"
REGISTRY_IMAGE=registry:2
WEB_IMAGE=nginx:alpine
ENGINE_IMAGE=docker:29-dind
REGISTRY_NODES="${PREFIX}registry-nodes"
REGISTRY_HOST="${PREFIX}registry-host"
PROVIDER="${PREFIX}provider"
HOST_ENGINE="${PREFIX}host"
REPOSITORY=ghcr.io/ianglennon/tierplan
WEB_REF="${REPOSITORY}-p54-web:1"
SERVER="${PREFIX}server"
DATA_VOLUME="${PREFIX}data"
STACK="${PREFIX}app"
SWARM_ENV=p54-a-swarm
HOST_ENV=p54-b-host
DOMAIN=rollout.example.com
APP="web.${DOMAIN}"
ON_NODE="/root/${PREFIX}work"
MADE="${ON_NODE}/made"
HOSTS_BACKUP="/root/${PREFIX}hosts"
HOSTS_MARK='# tierplan-p54'
CERTS_D=/etc/docker/certs.d/ghcr.io
CERTS_MARK="${CERTS_D}/tierplan-p54"
# How long the loops have, after End, to bring everything to the new version.
END_WAIT=600
IMAGE_VARIABLES=(SERVER_IMAGES AGENT_IMAGES INGRESS_IMAGES KEEPALIVED_IMAGES)
ALL_SCENARIOS="success proxy agent end"
SCENARIOS="${ROLLOUT_SCENARIOS:-${ALL_SCENARIOS}}"

refuse() {
  echo "FAIL: $*"
  echo "ROLLOUT FAIL"
  exit 1
}

# ---- what was asked for, and what is there ----

[[ "${SWARM_PREFIX}" =~ ^[a-z0-9]([a-z0-9-]{0,30}[a-z0-9])?$ ]] \
  || refuse "DEV_SWARM_PREFIX must be lower-case letters, digits and dashes, not \"${SWARM_PREFIX}\""
[[ "${SUBNET}" =~ ^([0-9]{1,3}\.[0-9]{1,3}\.[0-9]{1,3})\.0/24$ ]] \
  || refuse "DEV_SWARM_SUBNET must be a /24 such as 172.31.250.0/24, not \"${SUBNET}\""
NET="${BASH_REMATCH[1]}"
# Addresses of the swarm's network, high up, where Docker gives none out by itself.
REGISTRY_NODES_IP="${NET}.200"
REGISTRY_HOST_IP="${NET}.201"
PROVIDER_IP="${NET}.202"
VIP="${ROLLOUT_VIP:-${NET}.240}"

read -r -a PICKED <<<"${SCENARIOS}"
for scenario in "${PICKED[@]}"; do
  [[ " ${ALL_SCENARIOS} " == *" ${scenario} "* ]] || refuse "there is no scenario \"${scenario}\""
done
[[ "${ALL_SCENARIOS} " == "${PICKED[*]} "* ]] || refuse "scenarios are taken from the front of: ${ALL_SCENARIOS}"
VERSIONS=(v0.5.0)
for i in "${!PICKED[@]}"; do VERSIONS+=("v0.5.$((i + 1))"); done

for tool in "${DOCKER}" curl jq openssl flock awk sed; do
  command -v "${tool}" >/dev/null || refuse "${tool} is required"
done
# Held until the script ends. Without it the removal of what a stopped run left would take the
# installs of a run that is still going.
LOCK="${INSTALL_SHAPE_LOCK:-/tmp/tierplan-shape-smoke.lock}"
exec 9>>"${LOCK}" || refuse "the lock file ${LOCK} cannot be opened"
flock -n 9 || refuse "another run of rollout-smoke, self-update-shapes-smoke or install-shape-smoke holds ${LOCK}; wait for it to end"
for variable in "${IMAGE_VARIABLES[@]}"; do
  [ -n "${!variable:-}" ] || refuse "set ${variable}; run make rollout-smoke"
done

# needed prints every local image that the picked scenarios use.
needed() {
  local version
  for version in "${VERSIONS[@]}"; do
    printf '%s\n' "${SERVER_IMAGES}:${version}" "${AGENT_IMAGES}:${version}" "${INGRESS_IMAGES}:${version}" "${KEEPALIVED_IMAGES}:${version}"
    case "${version}" in
      v0.5.2) echo "${INGRESS_IMAGES}:broken-v0.5.2" ;;
      v0.5.3) echo "${AGENT_IMAGES}:mute" ;;
      v0.5.4) echo "${INGRESS_IMAGES}:broken-v0.5.4" ;;
    esac
  done
}

for image in $(needed); do
  "${DOCKER}" image inspect "${image}" >/dev/null 2>&1 || refuse "the image ${image} is not built; run make rollout-smoke"
done
for n in "${NODES[@]}"; do
  state="$("${DOCKER}" container inspect -f '{{index .Config.Labels "tierplan.dev-swarm"}} {{.State.Running}}' "${n}" 2>/dev/null || true)"
  case "${state}" in
    "true true") ;;
    "") refuse "the dev swarm node ${n} is not there; run scripts/dev-swarm.sh up" ;;
    "true "*) refuse "the dev swarm node ${n} is not running; run scripts/dev-swarm.sh up" ;;
    *) refuse "the container ${n} does not carry the dev swarm's label; it is left as it is" ;;
  esac
done

# ---- what is in the way ----

ENGINE="${M1}"
# made KIND prints what a run has recorded on the first manager as installed by it.
made() { eng sh -c "sed -n 's/^$1 //p' '${MADE}' 2>/dev/null || true"; }

# foreign_services prints the services that are a TierPlan agent, proxy or keepalived and are
# neither labelled as this script's nor recorded as installed by it.
foreign_services() {
  local ours filter id name
  ours="$(ndocker "${M1}" service ls --format '{{.ID}}' --filter "label=${LABEL_KEY}" && made service)"
  for filter in label=tierplan.agent=true label=tierplan.component=ingress name=tierplan-agent name=tierplan-ingress name=tierplan-keepalived; do
    ndocker "${M1}" service ls --format '{{.ID}} {{.Name}}' --filter "${filter}"
  done | sort -u | while read -r id name; do
    [ -z "${id}" ] || grep -qxF "${id}" <<<"${ours}" || echo "the service ${name}"
  done
}

# foreign_parts prints the containers of the product that no swarm service made, its volumes on the
# nodes, and its networks and secrets on the swarm, that are not recorded as installed by a run.
foreign_parts() {
  local n filter name volumes id
  for n in "${NODES[@]}"; do
    for filter in label=tierplan.agent=true label=tierplan.component=ingress name=tierplan-agent name=tierplan-ingress; do
      ndocker "${n}" ps -a --format "{{.Names}}|{{.Label \"com.docker.swarm.service.name\"}}|{{.Label \"${LABEL_KEY}\"}}" --filter "${filter}"
    done | sort -u | awk -F'|' -v n="${n}" '$1 != "" && $2 == "" && $3 == "" { print "the container " $1 " on " n }'
    volumes="$(made volume)"
    for filter in name=tierplan-agent name=tierplan-ingress; do
      ndocker "${n}" volume ls --format '{{.Name}}' --filter "${filter}"
    done | sort -u | while read -r name; do
      [ -z "${name}" ] || grep -qxF "${n} ${name}" <<<"${volumes}" || echo "the volume ${name} on ${n}"
    done
  done
  ndocker "${M1}" network ls --format '{{.ID}} {{.Name}}' | awk '$2 == "tierplan-ingress" || $2 == "tierplan-self"' \
    | while read -r id name; do
      grep -qxF "${id}" <<<"$(made network)" || echo "the network ${name}"
    done
  ndocker "${M1}" secret ls --format '{{.ID}} {{.Name}}' | awk '$2 ~ /^tierplan-/' | while read -r id name; do
    grep -qxF "${id}" <<<"$(made secret)" || echo "the secret ${name}"
  done
}

in_the_way="$(foreign_services)"
[ -z "${in_the_way}" ] || refuse "in the way on the dev swarm, not this script's: $(tr '\n' ',' <<<"${in_the_way}" | sed 's/,$//'); nothing was changed"
in_the_way="$(foreign_parts)"
[ -z "${in_the_way}" ] || refuse "in the way on the dev swarm, not this script's: $(tr '\n' ',' <<<"${in_the_way}" | sed 's/,$//'); nothing was changed"

foreign="$(
  for where in host "${NODES[@]}"; do
    unlabelled "${where}" ps -a --format '{{.Names}}' --filter "name=${PREFIX}"
    unlabelled "${where}" volume ls --format '{{.Name}}' --filter "name=${PREFIX}"
    unlabelled "${where}" network ls --format '{{.Name}}' --filter "name=${PREFIX}"
    unlabelled "${where}" images --format '{{.Repository}}:{{.Tag}}' --filter "reference=${PREFIX}*"
  done
  unlabelled "${M1}" service ls --format '{{.Name}}' --filter "name=${PREFIX}"
)"
[ -z "${foreign}" ] || refuse "something with the prefix ${PREFIX} is not this script's: $(tr '\n' ' ' <<<"${foreign}")"

for n in "${NODES[@]}"; do
  foreign="$(comm -23 \
    <(ndocker "${n}" images -q --no-trunc --filter "reference=${REPOSITORY}*:0.5.*" | sort -u) \
    <(ndocker "${n}" images -q --no-trunc --filter "label=${MARK}" | sort -u))"
  [ -z "${foreign}" ] || refuse "${n} has images of TierPlan 0.5 that are not this script's; they are left as they are"
  # The dev swarm points the name at the node itself; a run's own line is its own.
  addresses="$("${DOCKER}" exec "${n}" sh -c "grep -v '${HOSTS_MARK}\$' /etc/hosts | awk '\$1 !~ /^#/ { for (i = 2; i <= NF; i++) if (\$i == \"ghcr.io\") print \$1 }' | sort -u" </dev/null)"
  [ -z "${addresses}" ] || [ "${addresses}" = 127.0.0.1 ] \
    || refuse "the hosts file of ${n} leads ghcr.io to ${addresses//$'\n'/ }; the script does not change that"
  "${DOCKER}" exec "${n}" sh -c "[ ! -e '${CERTS_D}' ] || [ -e '${CERTS_MARK}' ]" </dev/null \
    || refuse "${n} has certificates for ghcr.io under ${CERTS_D} that are not this script's; they are left as they are"
  foreign="$(ndocker "${n}" ps --format '{{.Names}} {{.Ports}}' | grep -E ':(80|443|7480|7483)->' \
    | awk '{print $1}' | grep -Ev "^(${PREFIX}|tierplan-ingress|tierplan-agent)" || true)"
  [ -z "${foreign}" ] || refuse "port 80, 443, 7480 or 7483 of ${n} is published by: $(tr '\n' ' ' <<<"${foreign}")"
done
foreign="$(ndocker "${M1}" service ls --format '{{.Name}} {{.Ports}}' | grep -E ':(80|443|7480|7483)->' \
  | awk '{print $1}' | grep -Ev "^(${PREFIX}|tierplan-ingress)" || true)"
[ -z "${foreign}" ] || refuse "port 80, 443, 7480 or 7483 of the swarm is published by the service: $(tr '\n' ' ' <<<"${foreign}")"
foreign="$("${DOCKER}" network inspect -f '{{range .Containers}}{{.Name}} {{.IPv4Address}}{{"\n"}}{{end}}' "${SWARM_NETWORK}" \
  | awk -v a="${REGISTRY_NODES_IP}" -v b="${REGISTRY_HOST_IP}" -v c="${PROVIDER_IP}" -v d="${VIP}" -v p="${PREFIX}" \
    '{ split($2, x, "/"); if (index($1, p) != 1 && (x[1] == a || x[1] == b || x[1] == c || x[1] == d)) print $1 " has " x[1] }')"
[ -z "${foreign}" ] || refuse "an address of ${SWARM_NETWORK} that the run needs is taken: ${foreign//$'\n'/, }"
if [ -z "$(made service)" ] && eng ping -c 1 -W 1 "${VIP}" >/dev/null 2>&1; then
  refuse "something answers on ${VIP}, the virtual IP of the run; name another with ROLLOUT_VIP"
fi

# ---- state ----

umask 077
WORK="$(mktemp -d)"
SERVER_HOST="$("${DOCKER}" container inspect -f "{{(index .NetworkSettings.Networks \"${SWARM_NETWORK}\").IPAddress}}" "${M1}")"
PORT=7480
ENGINE_KIND=rollout
NAME="${SERVER}"
RELEASES_DIR="${ON_NODE}/selfupdatetest"
CERT_DIR="${ON_NODE}/certs"
HELPER_LOG_FLAGS='-f -t'
declare -A ID DIGEST VOLUMES_SEEN
PREPARED=""
INSTALLED=""
PROBE=""
SWARM_ID=""
HOST_ID=""
RUN_ID=""
RESTART_IN_AGENTS=""
RESTARTED=""
ORDER_BROKEN=""
ROLLOUT_BEGAN=0

# ---- clean-up ----

hdocker() { "${DOCKER}" exec "${HOST_ENGINE}" docker "$@" </dev/null; }
# on NODE SCRIPT runs the script on a node; on_in passes standard input on to it.
on() { "${DOCKER}" exec "$1" sh -c "$2" </dev/null; }
on_in() { "${DOCKER}" exec -i "$1" sh -c "$2"; }

record() { printf '%s\n' "$@" | eng_in sh -c 'cat >>"$1"' sh "${MADE}"; }

# note_volumes records the volumes that the containers of the run mount, while they are there: the
# agent's and the proxy's, and those that an image of the run declares.
note_volumes() {
  local n id name
  for n in "${NODES[@]}"; do
    for id in $(ndocker "${n}" ps -aq --filter "label=${MARK}=true" 2>/dev/null || true); do
      for name in $(ndocker "${n}" inspect -f '{{range .Mounts}}{{if eq .Type "volume"}}{{.Name}} {{end}}{{end}}' "${id}" 2>/dev/null || true); do
        [ -z "${VOLUMES_SEEN[${n}/${name}]:-}" ] || continue
        VOLUMES_SEEN[${n}/${name}]=1
        record "volume ${n} ${name}" || true
      done
    done
  done
}

# record_product records what the product has made on the swarm, which carries no label of the
# script's.
record_product() {
  local id
  for id in $(
    ndocker "${M1}" service ls --format '{{.ID}}' --filter label=tierplan.component=ingress
    ndocker "${M1}" service ls --format '{{.ID}}' --filter label=tierplan.component=keepalived
    ndocker "${M1}" service ls --format '{{.ID}}' --filter label=tierplan.agent=true
  ); do record "service ${id}"; done
  for id in $(ndocker "${M1}" network ls --format '{{.ID}} {{.Name}}' | awk '$2 == "tierplan-ingress" || $2 == "tierplan-self" {print $1}'); do
    record "network ${id}"
  done
  for id in $(ndocker "${M1}" secret ls --format '{{.ID}} {{.Name}}' | awk '$2 ~ /^tierplan-/ {print $1}'); do
    record "secret ${id}"
  done
}

# remove_swarm removes what the run has on the swarm and its nodes. Services, networks and secrets go
# by the label, by the record, or, in the run that installed the product, by what was not there when
# it started.
remove_swarm() {
  local _ n id kind name left=""
  [ -z "${INSTALLED}" ] || record_product || true
  note_volumes || true
  ndocker "${M1}" stack rm "${STACK}" >/dev/null 2>&1 || true
  for _ in $(seq 1 90); do
    for id in $(ndocker "${M1}" service ls --format '{{.ID}}' --filter "label=${LABEL_KEY}" || true) $(made service || true); do
      ndocker "${M1}" service rm "${id}" >/dev/null 2>&1 || true
    done
    left=""
    for n in "${NODES[@]}"; do
      for id in $(ndocker "${n}" ps -aq --filter "label=${MARK}=true" || true); do
        ndocker "${n}" rm -f -v "${id}" >/dev/null 2>&1 || true
        left="${left} container"
      done
    done
    for kind in secret network; do
      for id in $(made "${kind}" || true); do
        ndocker "${M1}" "${kind}" rm "${id}" >/dev/null 2>&1 || true
      done
    done
    for id in $(ndocker "${M1}" network ls -q --filter "label=com.docker.stack.namespace=${STACK}" || true); do
      ndocker "${M1}" network rm "${id}" >/dev/null 2>&1 || true
      left="${left} network"
    done
    while read -r n name; do
      [ -n "${name}" ] || continue
      ndocker "${n}" volume rm "${name}" >/dev/null 2>&1 || true
      [ -z "$(ndocker "${n}" volume ls -q --filter "name=${name}" 2>/dev/null || true)" ] || left="${left} volume"
    done <<<"$(made volume || true)"
    ndocker "${M1}" volume rm "${DATA_VOLUME}" >/dev/null 2>&1 || true
    for kind in secret network; do
      for id in $(made "${kind}" || true); do
        [ -z "$(ndocker "${M1}" "${kind}" ls -q --filter "id=${id}" 2>/dev/null || true)" ] || left="${left} ${kind}"
      done
    done
    [ -z "${left}" ] && break
    sleep 1
  done
  [ -z "${left}" ] || { echo "FAIL: something of this run could not be removed:${left}"; return 1; }
}

remove_all() {
  local n id name tag
  local removed=yes
  probe_stop
  stop_follower
  remove_swarm || removed=""
  for n in "${NODES[@]}"; do
    for id in $(ndocker "${n}" images -q --no-trunc --filter "label=${MARK}" | sort -u); do
      ndocker "${n}" rmi -f "${id}" >/dev/null 2>&1 || true
    done
    on "${n}" "[ -e '${HOSTS_BACKUP}' ] || exit 0; if grep -q '${HOSTS_MARK}\$' /etc/hosts; then cat '${HOSTS_BACKUP}' >/etc/hosts; fi; rm -f '${HOSTS_BACKUP}'" || true
    on "${n}" "[ -e '${CERTS_MARK}' ] || exit 0; made=\"\$(cat '${CERTS_MARK}')\"; rm -rf '${CERTS_D}'
      for d in \$made; do rmdir \"\$d\" 2>/dev/null || true; done" || true
  done
  # The record stays while something of it does, so that the next run still knows it as its own.
  [ -z "${removed}" ] || node_sh "rm -rf '${ON_NODE}'" || true
  for name in "${HOST_ENGINE}" "${REGISTRY_NODES}" "${REGISTRY_HOST}" "${PROVIDER}"; do
    for id in $("${DOCKER}" ps -aq --filter "name=^${name}\$" --filter "label=${LABEL_KEY}" || true); do
      "${DOCKER}" rm -f -v "${id}" >/dev/null 2>&1 || true
    done
  done
  # Also the tags of a run that was stopped: the lock is held, so no other run uses them.
  for tag in $("${DOCKER}" images --format '{{.Repository}}:{{.Tag}}' --filter "label=${MARK}" --filter "label=${LABEL_KEY}" | grep "^${PREFIX}" || true); do
    "${DOCKER}" rmi "${tag}" >/dev/null 2>&1 || true
  done
  INSTALLED=""
}

cleanup() {
  set +e
  [ -z "${PREPARED}" ] || remove_all
  PREPARED=""
  probe_stop
  rm -rf "${WORK}"
}
trap cleanup EXIT
trap 'exit 130' INT TERM HUP
trap '' PIPE

# Everything said from here on is kept as well, to be searched for what must not be in it.
exec 3>&1
exec > >(tee -i "${WORK}/output" >&3) 2>&1
TEE=$!

ADMIN_PW="$(openssl rand -hex 16)"
PROVIDER_TOKEN="p54-$(openssl rand -hex 16)"
printf '%s\n%s\n' "${ADMIN_PW}" "${PROVIDER_TOKEN}" >"${WORK}/canaries"

# no_secret_in FILE CANARIES: none of the lines of CANARIES is in FILE.
no_secret_in() { ! grep -qF -f <(sed '/^$/d;/^null$/d' "$2") "$1"; }

# step WHAT COMMAND... runs the command and tells how long it took.
step() {
  local what="$1" began="${SECONDS}" rc=0
  shift
  "$@" || rc=$?
  echo "NOTE: ${what} took $((SECONDS - began)) s"
  return "${rc}"
}

# until_true SECONDS COMMAND...: the command succeeds within that time.
until_true() {
  local deadline=$((SECONDS + $1))
  shift
  while ! "$@" >/dev/null 2>&1; do
    [ "${SECONDS}" -lt "${deadline}" ] || return 1
    sleep 2
  done
}

# ---- the run's images, registries and engines ----

# local_tag NAME is the tag of this run for an image of the run.
local_tag() { echo "${PREFIX}img:$1-$$"; }

# retag SOURCE NAME VERSION makes the image of this run from SOURCE, with the labels that the
# clean-up goes by. The version's label keeps apart two versions that are one build.
retag() {
  printf 'FROM %s\n' "$1" \
    | "${DOCKER}" buildx build --builder default --load -q --label "${LABEL}" --label "${MARK}=true" \
      --label "${MARK}.version=$3" -t "$(local_tag "$2")" - >/dev/null
}

prepare_images() {
  local source version
  local -a all=() good=()
  for source in "${REGISTRY_IMAGE}" "${WEB_IMAGE}" "${ENGINE_IMAGE}"; do
    "${DOCKER}" image inspect "${source}" >/dev/null 2>&1 || "${DOCKER}" pull -q "${source}" >/dev/null || return 1
  done
  retag "${REGISTRY_IMAGE}" registry 2 && retag "${WEB_IMAGE}" web 1 || return 1
  for version in "${VERSIONS[@]}"; do
    retag "${SERVER_IMAGES}:${version}" "server-${version}" "${version}" || return 1
    retag "${AGENT_IMAGES}:${version}" "agent-${version}" "${version}" || return 1
    retag "${INGRESS_IMAGES}:${version}" "ingress-${version}" "${version}" || return 1
    retag "${KEEPALIVED_IMAGES}:${version}" "keepalived-${version}" "${version}" || return 1
    all+=("$(local_tag "server-${version}")")
    good+=("$(local_tag "agent-${version}")" "$(local_tag "ingress-${version}")" "$(local_tag "keepalived-${version}")")
    case "${version}" in
      v0.5.2 | v0.5.4)
        retag "${INGRESS_IMAGES}:broken-${version}" "broken-ingress-${version}" "${version}" || return 1
        all+=("$(local_tag "broken-ingress-${version}")")
        ;;
      v0.5.3)
        retag "${AGENT_IMAGES}:mute" mute-agent "${version}" || return 1
        all+=("$(local_tag mute-agent)")
        ;;
    esac
  done
  "${DOCKER}" save "${all[@]}" "${good[@]}" "$(local_tag web)" | eng_in docker load >/dev/null
}

# leaf NAME SAN makes a certificate of the run's authority.
leaf() {
  local d="${WORK}/certs"
  openssl req -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -subj "/CN=$2" \
    -keyout "${d}/$1.key" -out "${d}/$1.csr" 2>/dev/null || return 1
  printf 'subjectAltName=DNS:%s\nextendedKeyUsage=serverAuth\n' "$2" >"${d}/$1.ext"
  openssl x509 -req -in "${d}/$1.csr" -CA "${d}/ca.crt" -CAkey "${d}/ca.key" -CAcreateserial -days 2 \
    -extfile "${d}/$1.ext" -out "${d}/$1.crt" 2>/dev/null
}

# mark_nodes makes the folder for the authority on every node, and says in it that it is the run's
# and which folders above it the run made. It comes before anything is written there.
mark_nodes() {
  local n
  for n in "${NODES[@]}"; do
    on "${n}" "made=; [ -d /etc/docker/certs.d ] || made=/etc/docker/certs.d; [ -d /etc/docker ] || made=\"\$made /etc/docker\"
      [ -e '${CERTS_MARK}' ] || { mkdir -p '${CERTS_D}' && echo \"\$made\" >'${CERTS_MARK}'; }" || return 1
  done
}

# prepare_nodes gives every node the authority and the name of its registry.
prepare_nodes() {
  local n
  for n in "${NODES[@]}"; do
    on_in "${n}" "cat >'${CERTS_D}/ca.crt'; chmod 644 '${CERTS_D}/ca.crt'" <"${WORK}/certs/ca.crt" || return 1
    # The hosts file is a mount, so it is written in place.
    on "${n}" "grep -q '${HOSTS_MARK}\$' /etc/hosts || cp /etc/hosts '${HOSTS_BACKUP}'
      { grep -vw ghcr.io '${HOSTS_BACKUP}'; echo '${REGISTRY_NODES_IP} ghcr.io ${HOSTS_MARK}'; } >/etc/hosts" || return 1
  done
}

# start_registry NAME ADDRESS starts a registry that answers as ghcr.io on the dev swarm's network.
start_registry() {
  "${DOCKER}" create --name "$1" --label "${LABEL}" --network "${SWARM_NETWORK}" --ip "$2" \
    -e REGISTRY_HTTP_ADDR=0.0.0.0:443 -e REGISTRY_HTTP_TLS_CERTIFICATE=/certs/registry.crt \
    -e REGISTRY_HTTP_TLS_KEY=/certs/registry.key "$(local_tag registry)" >/dev/null || return 1
  "${DOCKER}" cp "${WORK}/registry-certs/." "$1:/certs" >/dev/null || return 1
  "${DOCKER}" start "$1" >/dev/null
}

# start_provider starts what answers the server as its DNS provider: one zone, for any token.
start_provider() {
  local d="${WORK}/provider"
  mkdir -p "${d}"
  cp "${WORK}/certs/provider.crt" "${WORK}/certs/provider.key" "${d}/"
  cat >"${d}/default.conf" <<'EOF'
server {
  listen 443 ssl;
  server_name api.cloudflare.com;
  ssl_certificate /etc/nginx/run/provider.crt;
  ssl_certificate_key /etc/nginx/run/provider.key;
  location /client/v4/zones {
    default_type application/json;
    return 200 '{"success":true,"errors":[],"messages":[],"result":[{"id":"0123456789abcdef0123456789abcdef","name":"example.com"}],"result_info":{"page":1,"per_page":20,"count":1,"total_count":1,"total_pages":1}}';
  }
}
EOF
  "${DOCKER}" create --name "${PROVIDER}" --label "${LABEL}" --network "${SWARM_NETWORK}" --ip "${PROVIDER_IP}" \
    "$(local_tag web)" >/dev/null || return 1
  "${DOCKER}" cp "${d}/." "${PROVIDER}:/etc/nginx/run" >/dev/null || return 1
  "${DOCKER}" cp "${d}/default.conf" "${PROVIDER}:/etc/nginx/conf.d/default.conf" >/dev/null || return 1
  "${DOCKER}" start "${PROVIDER}" >/dev/null
}

# start_host_engine starts the standalone host: a Docker engine of its own on the same network.
start_host_engine() {
  "${DOCKER}" run -d --privileged --tmpfs /run:exec --name "${HOST_ENGINE}" --label "${LABEL}" --network "${SWARM_NETWORK}" \
    --add-host "ghcr.io:${REGISTRY_HOST_IP}" -e DOCKER_TLS_CERTDIR= "${ENGINE_IMAGE}" >/dev/null || return 1
  until_true 90 hdocker info || return 1
  "${DOCKER}" exec "${HOST_ENGINE}" mkdir -p "${CERTS_D}" </dev/null || return 1
  "${DOCKER}" exec -i "${HOST_ENGINE}" sh -c "cat >'${CERTS_D}/ca.crt'" <"${WORK}/certs/ca.crt"
}

# push_nodes NAME REF puts the image of the run NAME under REF in the nodes' registry.
push_nodes() {
  edocker tag "$(local_tag "$1")" "$2" && push "$2" && edocker rmi "$2" >/dev/null
}

# push_host is the same for the standalone host's registry, from its own engine.
push_host() {
  local _
  hdocker tag "$(local_tag "$1")" "$2" || return 1
  for _ in $(seq 1 30); do
    if hdocker push "$2" >/dev/null 2>&1; then
      hdocker rmi "$2" "$(local_tag "$1")" >/dev/null
      return
    fi
    sleep 1
  done
  return 1
}

# fill_registries pushes every version. The nodes' registry has the broken ones under their tags.
fill_registries() {
  local version tag name
  local -a good=()
  for version in "${VERSIONS[@]}"; do
    good+=("$(local_tag "agent-${version}")" "$(local_tag "ingress-${version}")" "$(local_tag "keepalived-${version}")")
  done
  "${DOCKER}" save "${good[@]}" | "${DOCKER}" exec -i "${HOST_ENGINE}" docker load >/dev/null || return 1
  for version in "${VERSIONS[@]}"; do
    tag="${version#v}"
    for name in agent ingress keepalived; do
      push_host "${name}-${version}" "${REPOSITORY}-${name}:${tag}" || return 1
    done
    case "${version}" in
      v0.5.2 | v0.5.4) push_nodes "broken-ingress-${version}" "${REPOSITORY}-ingress:${tag}" || return 1 ;;
      *) push_nodes "ingress-${version}" "${REPOSITORY}-ingress:${tag}" || return 1 ;;
    esac
    case "${version}" in
      v0.5.3) push_nodes mute-agent "${REPOSITORY}-agent:${tag}" || return 1 ;;
      *) push_nodes "agent-${version}" "${REPOSITORY}-agent:${tag}" || return 1 ;;
    esac
    push_nodes "keepalived-${version}" "${REPOSITORY}-keepalived:${tag}" || return 1
    # publish takes the name of a variable, and records the digest for the file of releases.
    # shellcheck disable=SC2034
    local source
    source="$(local_tag "server-${version}")"
    publish source "${version}" || return 1
  done
  push_nodes web "${WEB_REF}"
}

prepare() {
  PREPARED=yes
  node_sh "mkdir -p '${ON_NODE}'" || return 1
  prepare_images || { bad "the images of the run could not be made and loaded"; return 1; }
  mark_nodes || { bad "the folder for the authority could not be made on a node"; return 1; }
  certificates && leaf provider api.cloudflare.com && leaf app "${APP}" || { bad "the certificates could not be made"; return 1; }
  # The first line of each key's body: none of them may turn up in the output.
  local key
  for key in ca registry provider app; do sed -n 2p "${WORK}/certs/${key}.key" >>"${WORK}/canaries"; done
  mkdir -p "${WORK}/registry-certs"
  cp "${WORK}/certs/registry.crt" "${WORK}/certs/registry.key" "${WORK}/registry-certs/"
  engine_put "${CERT_DIR}/ca.crt" <"${WORK}/certs/ca.crt" || return 1
  prepare_nodes || { bad "a node could not be given the registry's name and authority"; return 1; }
  start_registry "${REGISTRY_NODES}" "${REGISTRY_NODES_IP}" && start_registry "${REGISTRY_HOST}" "${REGISTRY_HOST_IP}" \
    && start_provider || { bad "a registry or the provider could not be started"; return 1; }
  start_host_engine || { bad "the standalone host's engine could not be started"; return 1; }
  local n
  for n in "${NODES[@]}"; do
    # Before anything is pushed: the name must lead to the run's registry and nowhere else.
    [ "$(on "${n}" 'getent hosts ghcr.io' | awk '{print $1}')" = "${REGISTRY_NODES_IP}" ] \
      || { bad "ghcr.io does not lead to the run's registry on ${n}"; return 1; }
  done
  fill_registries || { bad "the versions could not be pushed to the registries"; return 1; }
  pass "two registries answer as ghcr.io, one for the nodes and one for the standalone host"
}

# ---- what is on the engines ----

# spec_tag SERVICE is the tag of the image that the service names.
spec_tag() {
  local image
  image="$(ndocker "${M1}" service inspect --format '{{.Spec.TaskTemplate.ContainerSpec.Image}}' "$1")" || return 1
  image="${image%%@*}"
  echo "${image##*:}"
}

# containers_of SERVICE prints "node container" of every running task of it.
containers_of() {
  local n id
  for n in "${NODES[@]}"; do
    for id in $(ndocker "${n}" ps -q --no-trunc --filter "label=com.docker.swarm.service.name=$1"); do
      echo "${n} ${id}"
    done
  done
}

# agent_containers is every agent container there is, to see whether one was touched.
agent_containers() {
  containers_of tierplan-agent
  echo "host $(hdocker ps -q --no-trunc --filter name=tierplan-agent)"
}

# parts is every container of the agents, proxies and keepalived, with the image each runs.
parts() {
  local n
  for n in "${NODES[@]}"; do
    ndocker "${n}" ps --no-trunc --format "${n} {{.ID}} {{.Image}}" --filter label=com.docker.swarm.service.name \
      | { grep -E ' ghcr\.io/ianglennon/tierplan-(agent|ingress|keepalived)[:@]' || true; } | sort
  done
  hdocker ps --no-trunc --format 'host {{.ID}} {{.Image}}' | sort
}

# created TIME is the time in nanoseconds, to be compared as a number.
created() { date -d "$1" +%s%N; }

# created_of SERVICE prints when each running task's container of it was made, in order.
created_of() {
  local n id
  containers_of "$1" | while read -r n id; do
    created "$(ndocker "${n}" inspect -f '{{.Created}}' "${id}")"
  done | sort -n
}

# in_stage_order: the swarm's proxies were made before its keepalived, that before the standalone
# host's proxy, and all of them before any agent.
in_stage_order() {
  local proxies keepalived host_proxy agents
  proxies="$(created_of tierplan-ingress)" || return 1
  keepalived="$(created_of tierplan-keepalived)" || return 1
  host_proxy="$(created "$(hdocker inspect -f '{{.Created}}' "$(hdocker ps -q --filter label=tierplan.component=ingress | head -n 1)")")" || return 1
  agents="$(created_of tierplan-agent)" || return 1
  [ -n "${proxies}" ] && [ -n "${keepalived}" ] && [ -n "${agents}" ] \
    && [ "$(tail -n 1 <<<"${proxies}")" -lt "$(head -n 1 <<<"${keepalived}")" ] \
    && [ "$(tail -n 1 <<<"${keepalived}")" -lt "${host_proxy}" ] \
    && [ "${host_proxy}" -lt "$(head -n 1 <<<"${agents}")" ] && return 0
  echo "  created: proxies until $(tail -n 1 <<<"${proxies}"), keepalived $(head -n 1 <<<"${keepalived}") to $(tail -n 1 <<<"${keepalived}"), host proxy ${host_proxy}, agents from $(head -n 1 <<<"${agents}")"
  return 1
}

# agents_on ENV VERSION COUNT: COUNT agents of the environment are connected on VERSION.
agents_on() {
  api GET "/api/env/$1/agents"
  [ "${CODE}" = 200 ] && [ "$(answer "[.items[] | select(.status == \"active\" and .connected and (.agentVersion | ltrimstr(\"v\")) == \"${2#v}\")] | length")" = "$3" ]
}

# nodes_on ENV VERSION COUNT: COUNT proxies of the environment are on VERSION.
nodes_on() {
  api GET "/api/env/$1/ingress/nodes"
  [ "${CODE}" = 200 ] && [ "$(answer "[.items[] | select(.status == \"active\" and (.version | ltrimstr(\"v\")) == \"${2#v}\" and .health == \"ok\")] | length")" = "$3" ]
}

swarm_proxies_on() { [ "$(spec_tag tierplan-ingress)" = "${1#v}" ] && nodes_on "${SWARM_ID}" "$1" "${#NODES[@]}"; }
host_proxy_on() {
  [ "$(hdocker ps --format '{{.Image}}' --filter label=tierplan.component=ingress | sed 's/@.*//')" = "${REPOSITORY}-ingress:${1#v}" ] \
    && nodes_on "${HOST_ID}" "$1" 1
}
keepalived_on() { [ "$(spec_tag tierplan-keepalived)" = "${1#v}" ]; }
swarm_agents_on() { agents_on "${SWARM_ID}" "$1" "${#NODES[@]}"; }
host_agent_on() { agents_on "${HOST_ID}" "$1" 1; }

# not_on VERSION prints the parts that are not on VERSION.
not_on() {
  local part
  for part in swarm_proxies host_proxy keepalived swarm_agents host_agent; do
    "${part}_on" "$1" >/dev/null 2>&1 || echo -n "${part//_/ }, "
  done
}

all_on() { [ -z "$(not_on "$1")" ]; }

every_image_is() {
  until_true 180 all_on "$1" && return 0
  echo "  not on $1: $(not_on "$1")"
  return 1
}

# ---- the virtual IP ----

app_url="https://${APP}/"

route_answers_at() {
  [ "$(curl -sS -o /dev/null -w '%{http_code}' --max-time 5 --cacert "${WORK}/certs/ca.crt" --resolve "${APP}:443:$1" "${app_url}" 2>/dev/null)" = 200 ]
}

route_answers() { until_true 120 route_answers_at "${VIP}"; }

# probe_start asks the route through the virtual IP twice a second until probe_stop.
probe_start() {
  : >"${WORK}/probe"
  local parent=$$
  (
    trap - EXIT
    while kill -0 "${parent}" 2>/dev/null; do
      code="$(curl -sS -o /dev/null -w '%{http_code}' --max-time 2 --cacert "${WORK}/certs/ca.crt" --resolve "${APP}:443:${VIP}" "${app_url}" 2>/dev/null)" || true
      echo "$(date +%s%3N) ${code:-000}" >>"${WORK}/probe"
      sleep 0.5
    done
  ) 9>&- >/dev/null 2>&1 &
  PROBE=$!
}

probe_stop() {
  [ -z "${PROBE}" ] || kill "${PROBE}" >/dev/null 2>&1 || true
  PROBE=""
}

# longest_dark SINCE prints the longest time, in seconds, between two answers after SINCE (ms).
longest_dark() {
  awk -v since="$1" '$1 >= since && $2 == 200 { if (last && $1 - last > most) most = $1 - last; last = $1 } END { printf "%.1f", most / 1000 }' "${WORK}/probe"
}

# ---- the server and its environments ----

start_server() {
  local -a hosts=(--add-host "api.cloudflare.com:${PROVIDER_IP}" --add-host acme-v02.api.letsencrypt.org:127.0.0.1
    --add-host acme-staging-v02.api.letsencrypt.org:127.0.0.1 --add-host "ghcr.io:${REGISTRY_NODES_IP}")
  ndocker "${M1}" volume create --label "${LABEL}" "${DATA_VOLUME}" >/dev/null || return 1
  # The server trusts the run's authority and no other, so it reaches nothing outside.
  ndocker "${M1}" run -d --name "${SERVER}" --label "${LABEL}" --restart unless-stopped -p 7480:7480 \
    -v "${DATA_VOLUME}:/data" -v "${SOCKET}:${SOCKET}" -v "${RELEASES_DIR}:/selfupdatetest:ro" \
    -v "${CERT_DIR}/ca.crt:/run/p54-ca.crt:ro" -e SSL_CERT_FILE=/run/p54-ca.crt "${hosts[@]}" \
    "${REPOSITORY}:${VERSIONS[0]#v}" >/dev/null
}

restart_server() {
  edocker restart -t 30 "${SERVER}" >/dev/null && server_up "${SERVER}"
}

# install_swarm_env makes the swarm's environment and runs the product's own command on the first
# manager, with the script's label on the service and leave for the privileged keepalived.
install_swarm_env() {
  local command extra
  api POST /api/environments "$(jq -cn --arg n "${SWARM_ENV}" '{kind: "agent", name: $n}')"
  [ "${CODE}" = 201 ] || { echo "  status ${CODE} $(answer '.type // .title')"; return 1; }
  SWARM_ID="$(answer .id)"
  answer .install.joinToken >>"${WORK}/canaries"
  command="$(answer .install.swarm.command)"
  extra=" --label ${LABEL} --env TIERPLAN_AGENT_ALLOW_PRIVILEGED_SERVICES=true --label tierplan.agent=true"
  [[ "${command}" == *" --label tierplan.agent=true"* ]] || { echo "  the install command has not the label to add to"; return 1; }
  INSTALLED=yes
  # The command holds the join token: it goes on standard input, and nothing of it is printed.
  printf '%s\n' "${command/ --label tierplan.agent=true/${extra}}" | eng_in sh >/dev/null 2>&1 \
    || { echo "  the install command of the swarm's agents failed"; return 1; }
  until_true 240 swarm_agents_on "${VERSIONS[0]}" || { echo "  the four agents did not connect"; return 1; }
}

install_host_env() {
  api POST /api/environments "$(jq -cn --arg n "${HOST_ENV}" '{kind: "agent", name: $n}')"
  [ "${CODE}" = 201 ] || { echo "  status ${CODE} $(answer '.type // .title')"; return 1; }
  HOST_ID="$(answer .id)"
  answer .install.joinToken >>"${WORK}/canaries"
  answer .install.standalone.command | "${DOCKER}" exec -i "${HOST_ENGINE}" sh >/dev/null 2>&1 \
    || { echo "  the install command of the host's agent failed"; return 1; }
  until_true 180 host_agent_on "${VERSIONS[0]}" || { echo "  the host's agent did not connect"; return 1; }
}

# job_done PATH: the job of an ingress route ends done.
job_done() {
  local state="" _
  for _ in $(seq 1 180); do
    api GET "$1"
    state="$(answer .state)"
    case "${state}" in
      "" | null | running) sleep 2 ;;
      done) return 0 ;;
      *) break ;;
    esac
  done
  echo "  job ${state}: $(answer '[.items[] | select(.state == "failed") | {name, code}] | tojson' | cut -c1-400)"
  return 1
}

# ingress_job ENV PATH BODY sends a change of the environment's ingress and waits for its job.
ingress_job() {
  api POST "/api/env/$1/ingress/$2" "$3"
  [ "${CODE}" = 202 ] || { echo "  status ${CODE} $(answer '.type // .title') $(answer .detail)"; return 1; }
  job_done "/api/env/$1/ingress/jobs/$(answer .jobId)"
}

# claim_app registers the domain, uploads the route's certificate and deploys a stack on it.
claim_app() {
  local stack job version compose
  api POST "/api/env/${SWARM_ID}/ingress/domains" \
    "$(T="${PROVIDER_TOKEN}" jq -cn --arg s "${DOMAIN}" '{suffix: $s, issuer: "staging", token: env.T}')"
  [[ "${CODE}" == 2?? ]] || { echo "  the domain: ${CODE} $(answer '.type // .title') $(answer .detail)"; return 1; }
  api POST "/api/env/${SWARM_ID}/ingress/certificates/upload" \
    "$(jq -cn --arg h "${APP}" --rawfile c <(cat "${WORK}/certs/app.crt" "${WORK}/certs/ca.crt") --rawfile k "${WORK}/certs/app.key" \
      '{hostname: $h, certificatePem: $c, privateKeyPem: $k}')"
  [ "${CODE}" = 201 ] || { echo "  the certificate: ${CODE} $(answer '.type // .title') $(answer .detail)"; return 1; }
  compose="$(printf 'services:\n  web:\n    image: %s\n    deploy:\n      labels:\n        tierplan.ingress.host: %s\n        tierplan.ingress.port: "80"\n' "${WEB_REF}" "${APP}")"
  api POST "/api/env/${SWARM_ID}/stacks" "$(jq -cn --arg n "${STACK}" --arg c "${compose}" '{name: $n, compose: $c}')"
  [ "${CODE}" = 201 ] || { echo "  the stack: ${CODE} $(answer '.type // .title')"; return 1; }
  stack="$(answer .id)"
  api GET "/api/env/${SWARM_ID}/stacks/${stack}/draft"
  version="$(answer .version)"
  api POST "/api/env/${SWARM_ID}/stacks/${stack}/deploys" "$(jq -cn --argjson v "${version}" '{draftVersion: $v}')"
  [ "${CODE}" = 202 ] || { echo "  the deploy: ${CODE} $(answer '.type // .title') $(answer .detail)"; return 1; }
  job="$(answer .jobId)"
  job_done "/api/env/${SWARM_ID}/stacks/${stack}/deploys/${job}" || return 1
  until_true 180 route_answers_at "${SERVER_HOST}" || { echo "  the route does not answer on the first manager"; return 1; }
}

vip_has_one_holder() {
  api GET "/api/env/${SWARM_ID}/ingress/vip"
  [ "${CODE}" = 200 ] && [ "$(answer .holder.state)" = one ]
}

install() {
  releases "${VERSIONS[0]}" "${VERSIONS[1]}" || { bad "the file of releases could not be written"; return 1; }
  start_server || { bad "TierPlan ${VERSIONS[0]} could not be started"; return 1; }
  server_up "${SERVER}" || { bad "TierPlan ${VERSIONS[0]} did not answer within 120 seconds"; return 1; }
  set_up "${SERVER}" || { bad "the first admin could not be made"; return 1; }
  api PATCH /api/settings "$(jq -cn --arg url "https://${SERVER_HOST}:7480" '{agentUrl: $url}')"
  [ "${CODE}" = 200 ] || { bad "the agent URL was refused" "${CODE} $(answer '.type // .title')"; return 1; }
  # The server signs its certificate anew, with the agent URL's name, at the next start.
  restart_server || { bad "TierPlan did not answer after it was started again"; return 1; }
  step "the swarm's agents" install_swarm_env || { bad "the swarm environment could not be installed"; return 1; }
  step "the host's agent" install_host_env || { bad "the standalone environment could not be installed"; return 1; }
  local id
  for id in "${SWARM_ID}" "${HOST_ID}"; do
    api PATCH "/api/env/${id}" '{"autoUpdate":true}'
    [ "${CODE}" = 200 ] || { bad "auto-update could not be switched on" "${CODE}"; return 1; }
    step "ingress of an environment" ingress_job "${id}" enable '{}' || { bad "ingress could not be switched on"; return 1; }
    record_product || return 1
  done
  until_true 300 swarm_proxies_on "${VERSIONS[0]}" && until_true 300 host_proxy_on "${VERSIONS[0]}" \
    || { bad "the proxies did not become ready" "$(not_on "${VERSIONS[0]}")"; return 1; }
  step "the domain, its certificate and the stack" claim_app || { bad "the route could not be set up"; return 1; }
  step "the virtual IP" ingress_job "${SWARM_ID}" vip "$(jq -cn --arg a "${VIP}/24" '{address: $a}')" \
    || { bad "the virtual IP could not be switched on"; return 1; }
  record_product || return 1
  note_volumes
  until_true 120 vip_has_one_holder && route_answers || { bad "the route does not answer through the virtual IP"; return 1; }
  probe_start
  MOUNT="$(edocker volume inspect -f '{{.Mountpoint}}' "${DATA_VOLUME}")" || { bad "the data volume cannot be found"; return 1; }
  FOLDER="${MOUNT}/selfupdate"
  check "the server is ${VERSIONS[0]}" is_version "${VERSIONS[0]}"
  check "every agent, proxy and keepalived is on ${VERSIONS[0]}" every_image_is "${VERSIONS[0]}"
}

# ---- an update and its rollout ----

audit_count() {
  api GET "/api/audit?action=$1&limit=100"
  [ "${CODE}" = 200 ] && answer '.items | length'
}

# audited ACTION BEFORE: there are more entries of ACTION than BEFORE.
audited() {
  local now
  now="$(audit_count "$1")" || return 1
  [ "${now}" -gt "$2" ] && return 0
  echo "  ${now} entries of $1, ${2} before"
  return 1
}

plan_names_both() {
  api GET /api/settings/self-update/rollout/plan
  [ "${CODE}" = 200 ] && jq -e --arg a "${SWARM_ENV}" --arg b "${HOST_ENV}" \
    '[.environments[].name] | index($a) != null and index($b) != null' "${WORK}/api.out" >/dev/null && return 0
  echo "  status ${CODE}, $(answer '. | tojson' | cut -c1-600)"
  return 1
}

# on_probation BEFORE watches the engines until the update has a result: the rollout starts after
# it, so nothing of the parts may change before.
on_probation() {
  local now samples=0 deadline=$((SECONDS + 420))
  while [ "${SECONDS}" -lt "${deadline}" ]; do
    now="$(parts)"
    has_result && break
    [ "${now}" = "$1" ] || { echo "  a part changed before the update had a result"; return 1; }
    samples=$((samples + 1))
    sleep 2
  done
  has_result || { echo "  the update has no result after 420 seconds"; return 1; }
  [ "${samples}" -gt 0 ] || { echo "  the update had its result before anything could be looked at"; return 1; }
  echo "NOTE: ${samples} looks during the update, nothing of the parts changed"
}

# hold_over: the server holds no change for its own update any more. It does so until it has read
# the helper's result, which is a moment after the helper is gone, and a sign-in is a change.
hold_over() {
  api GET /api/version
  [ "${CODE}" != curl-failed ] && [ -s "${WORK}/answer-headers" ] && ! held
}

# update_to FROM TO updates the server as the page does and checks that the rollout waits.
update_to() {
  local before
  releases "$1" "$2" || { bad "the file of releases could not be written"; return 1; }
  offered "$2" || { bad "$2 is not offered"; return 1; }
  button_shows || { bad "the button does not show"; return 1; }
  step "the download of $2" downloads "$2" || { bad "$2 could not be downloaded"; return 1; }
  all_checks_pass || { bad "the checks before the update do not pass"; return 1; }
  check "the list names both environments" plan_names_both
  before="$(parts)"
  : >"${WORK}/helper.log"
  post_start || { bad "the update was not started"; return 1; }
  follow_helper
  check "nothing is touched while the new server is on probation" on_probation "${before}"
  wait_helper_gone || { bad "the update's helper did not end"; return 1; }
  result_is updated "" || { bad "the server was not updated to $2"; return 1; }
  server_up "${SERVER}" || { bad "TierPlan $2 does not answer"; return 1; }
  ROLLOUT_BEGAN="${SECONDS}"
  until_true 120 hold_over || { bad "TierPlan $2 still holds its changes after 120 seconds"; return 1; }
  sign_in || { bad "the admin could not sign in"; return 1; }
  check "the server is $2" is_version "$2"
}

read_rollout() {
  api GET /api/settings/self-update/rollout
  [ "${CODE}" = 200 ]
}

# note_parts keeps at which looks a part of the rollout was still waiting and at which it was settled.
note_parts() {
  jq -r --arg now "${SECONDS}" '.run.to as $to | .rows | group_by([.environment, .kind])[]
    | (if all(.[]; .state == "queued") then "queued"
       elif all(.[]; .state == "done" or .state == "failed" or .state == "skipped" or .state == "manual") then "settled"
       else empty end) as $seen
    | [$now, $seen, $to, .[0].kind + " in " + .[0].environment] | @tsv' "${WORK}/api.out" >>"${WORK}/times"
}

# part_times TO tells how long each part of the rollout to TO took, from the last look that had it
# waiting, or else from the server's answer after its update, to the first that had it settled. It
# checks nothing: the numbers are what the coordinator's limits are compared with.
part_times() {
  awk -F'\t' -v to="$1" -v began="${ROLLOUT_BEGAN}" '
    $3 != to { next }
    $2 == "queued" { queued[$4] = $1; next }
    !($4 in settled) { settled[$4] = $1 }
    END { for (part in settled) printf "NOTE: %s: %s took at most %d s\n", to, part, settled[part] - (part in queued ? queued[part] : began) }
  ' "${WORK}/times" | sort
}

# rows_in_order: of the proxies and keepalived at most one part is under way, and no agent while one
# of them still waits or runs.
rows_in_order() {
  jq -e '
    def under: .state == "updating" or .state == "verifying";
    def first: .kind == "proxy" or .kind == "keepalived";
    ([.rows[] | select(first and under) | .environment + " " + .kind] | unique | length) <= 1
    and (([.rows[] | select(.kind == "agent" and under)] | length) == 0
      or ([.rows[] | select(first and (under or .state == "queued"))] | length) == 0)' "${WORK}/api.out" >/dev/null
}

rows_now() { answer '[.rows[] | "\(.environment)/\(.kind)/\(.node // "-"):\(.state)"] | join(" ")' | cut -c1-900; }

# wait_rollout TO STATE SECONDS follows the page's route until the rollout to TO is in STATE, and
# watches the order on the way. In the agent stage it restarts the server once when asked to.
wait_rollout() {
  local deadline=$((SECONDS + $3)) state="" looks=0
  while [ "${SECONDS}" -lt "${deadline}" ]; do
    if read_rollout && [ "$(answer '.run.to // ""')" = "$1" ]; then
      state="$(answer .run.state)"
      RUN_ID="$(answer .run.id)"
      [ -n "${ORDER_BROKEN}" ] || rows_in_order || ORDER_BROKEN="$(rows_now)"
      if [ -n "${RESTART_IN_AGENTS}" ] && [ -z "${RESTARTED}" ] \
        && jq -e 'any(.rows[]; .kind == "agent" and (.state == "updating" or .state == "verifying"))' "${WORK}/api.out" >/dev/null; then
        echo "NOTE: the server is restarted while agents are being updated"
        restart_server || return 1
        sign_in || return 1
        RESTARTED=yes
        continue
      fi
      note_parts
      [ "${state}" != "$2" ] || { part_times "$1"; return 0; }
      case "${state}" in
        halted | done | ended | failed | superseded)
          echo "  the rollout to $1 is ${state}, not $2: $(rows_now)"
          return 1
          ;;
      esac
    fi
    looks=$((looks + 1))
    [ $((looks % 5)) -ne 1 ] || note_volumes
    sleep 3
  done
  echo "  status ${CODE}, the rollout to $1 is ${state:-not there} after $3 seconds: $(rows_now)"
  return 1
}

# bell_has ID VERSION: the bell has exactly one entry ID, and it is of the rollout to VERSION.
bell_has() {
  api GET /api/warnings
  [ "${CODE}" = 200 ] && jq -e --arg i "$1" --arg t "$2" \
    '[.items[] | select(.id == $i)] | length == 1 and .[0].rollout.to == $t' "${WORK}/api.out" >/dev/null && return 0
  echo "  status ${CODE}, $(answer '[.items[] | {id, rollout}] | tojson' | cut -c1-600)"
  return 1
}

failed_row() { answer "[.rows[] | select(.state == \"failed\" and .kind == \"$1\")][0].id // \"\""; }

# decide ACTION PASSWORD [ROW] sends Try again (retry), Skip and continue (skip) or End (end).
decide() {
  api POST "/api/settings/self-update/rollout/$1" \
    "$(P="$2" jq -cn --arg run "${RUN_ID}" --arg row "${3:-}" '{runId: $run, currentPassword: env.P} + (if $row == "" then {} else {rowId: $row} end)')"
}

decided() {
  decide "$@"
  [ "${CODE}" = 204 ] && return 0
  echo "  status ${CODE} $(answer '.type // .title')"
  return 1
}

wrong_password_changes_nothing() {
  decide retry "wrong-$(openssl rand -hex 8)" "$1"
  [ "${CODE}" = 422 ] && grep -q current_password_incorrect "${WORK}/api.out" \
    && read_rollout && [ "$(answer .run.state)" = halted ] && return 0
  echo "  status ${CODE} $(answer '.type // .run.state')"
  return 1
}

# halted_at_the_swarm KIND: the failed rows are the swarm's of this kind, and the service went back.
halted_at_the_swarm() {
  read_rollout && jq -e --arg e "${SWARM_ENV}" --arg k "$1" \
    '[.rows[] | select(.state == "failed")] | length > 0 and all(.environment == $e and .kind == $k) and any(.rollback == "done")' \
    "${WORK}/api.out" >/dev/null && return 0
  echo "  $(answer '[.rows[] | select(.state == "failed") | {environment, kind, node, reason, rollback}] | tojson' | cut -c1-600)"
  return 1
}

host_proxy_waits() {
  read_rollout && jq -e --arg e "${HOST_ENV}" \
    '[.rows[] | select(.environment == $e and .kind == "proxy")] | length > 0 and all(.state == "queued")' "${WORK}/api.out" >/dev/null
}

# same_agents BEFORE: no agent container was made anew.
same_agents() {
  local now
  now="$(agent_containers)"
  [ "${now}" = "$1" ] && return 0
  echo "  the agent containers changed"
  return 1
}

nodes_that_ran() {
  ndocker "${M1}" service ps --no-trunc --format '{{.Node}} {{.Image}}' "$1" \
    | awk -v t=":$2" '{ image = $2; sub(/@.*/, "", image); if (substr(image, length(image) - length(t) + 1) == t) print $1 }' | sort -u | grep -c . || true
}

first_node_only() {
  local nodes
  nodes="$(nodes_that_ran tierplan-agent "${1#v}")"
  [ "${nodes}" = 1 ] && return 0
  echo "  ${nodes} nodes had a task of $1"
  return 1
}

rolled_back_by_itself() {
  local state
  state="$(ndocker "${M1}" service inspect --format '{{.UpdateStatus.State}}' tierplan-agent)" || return 1
  [ "${state}" = rollback_completed ] && [ "$(spec_tag tierplan-agent)" = "${1#v}" ] && return 0
  echo "  the service is ${state} on $(spec_tag tierplan-agent)"
  return 1
}

swarm_rows_skipped() {
  read_rollout && jq -e --arg e "${SWARM_ENV}" \
    '[.rows[] | select(.environment == $e and .kind == "agent")] | length > 0 and any(.state == "skipped") and all(.state != "failed")' \
    "${WORK}/api.out" >/dev/null && return 0
  echo "  $(rows_now)"
  return 1
}

rest_is_done() {
  until_true 120 swarm_proxies_on "$1" && until_true 60 host_proxy_on "$1" && until_true 60 keepalived_on "$1" \
    && until_true 180 host_agent_on "$1" && return 0
  echo "  not on $1: $(not_on "$1")"
  return 1
}

# stays_skipped VERSION: two more rounds of the ingress loop and a new connection of every agent,
# which is when the updater looks, and the skipped agents are still on VERSION.
stays_skipped() {
  local before
  before="$(containers_of tierplan-agent)"
  sleep 130
  restart_server && sign_in || return 1
  until_true 180 swarm_agents_on "$1" || { echo "  the agents are not all connected on $1"; return 1; }
  sleep 60
  [ "$(containers_of tierplan-agent)" = "${before}" ] && swarm_agents_on "$1" && return 0
  echo "  a skipped agent was updated all the same"
  return 1
}

after_end_all_on() {
  local began="${SECONDS}"
  if until_true "${END_WAIT}" all_on "$1"; then
    echo "NOTE: after End everything was on $1 in $((SECONDS - began)) s"
    return 0
  fi
  echo "  ${END_WAIT} seconds after End not on $1: $(not_on "$1")"
  return 1
}

# ---- the four scenarios ----

scenario_success() {
  local completed started updates agents since
  completed="$(audit_count rollout.completed)" && started="$(audit_count rollout.started)" \
    && updates="$(audit_count update.completed)" && agents="$(audit_count agent.updated)" || return 1
  since="$(date +%s%3N)"
  RESTART_IN_AGENTS=yes
  RESTARTED=""
  ORDER_BROKEN=""
  step "the server's update" update_to v0.5.0 v0.5.1 || return 1
  step "the rollout" wait_rollout v0.5.1 "done" 2400 || { bad "the rollout to v0.5.1 is done"; return 1; }
  RESTART_IN_AGENTS=""
  pass "the page's route says done"
  check "the proxies went one environment at a time, then the virtual IP, then the agents" test -z "${ORDER_BROKEN}"
  [ -z "${ORDER_BROKEN}" ] || echo "  ${ORDER_BROKEN}"
  check "the containers were made in that order" in_stage_order
  check "the server was restarted in the agent stage and the rollout went on" test -n "${RESTARTED}"
  check "every image is the new one" every_image_is v0.5.1
  check "a route answers through the virtual IP" route_answers
  check "the audit log has the update's end" audited update.completed "${updates}"
  check "the audit log has the rollout's start" audited rollout.started "${started}"
  check "the audit log has the agents' update" audited agent.updated "${agents}"
  check "the audit log has the rollout's end" audited rollout.completed "${completed}"
  check "the bell has its one entry" bell_has rollout_finished v0.5.1
  echo "NOTE: success: the virtual IP did not answer for at most $(longest_dark "${since}") s"
}

scenario_proxy() {
  local agents stopped retried row since
  stopped="$(audit_count rollout.part_failed)" && retried="$(audit_count rollout.retried)" || return 1
  since="$(date +%s%3N)"
  ORDER_BROKEN=""
  agents="$(agent_containers)"
  step "the server's update" update_to v0.5.1 v0.5.2 || return 1
  step "the halt" wait_rollout v0.5.2 halted 1800 || { bad "the rollout to v0.5.2 halts"; return 1; }
  check "it halted at the first environment's proxies" halted_at_the_swarm proxy
  check "the second environment was not begun" host_proxy_waits
  check "the proxies are back on the version before" until_true 180 swarm_proxies_on v0.5.1
  check "they answer" route_answers
  check "no agent was touched" same_agents "${agents}"
  check "the bell says stopped" bell_has rollout_stopped v0.5.2
  check "the audit log has the failed part" audited rollout.part_failed "${stopped}"
  read_rollout || return 1
  row="$(failed_row proxy)"
  [ -n "${row}" ] || { bad "there is a failed row to try again"; return 1; }
  check "a wrong password is refused" wrong_password_changes_nothing "${row}"
  push_nodes ingress-v0.5.2 "${REPOSITORY}-ingress:0.5.2" || { bad "the good proxy could not be put under the tag"; return 1; }
  check "Try again is taken" decided retry "${ADMIN_PW}" "${row}"
  step "the rollout" wait_rollout v0.5.2 "done" 2400 || { bad "the rollout to v0.5.2 is done"; return 1; }
  pass "the rollout to v0.5.2 is done"
  check "the order held" test -z "${ORDER_BROKEN}"
  check "every image is the new one" every_image_is v0.5.2
  check "a route answers through the virtual IP" route_answers
  check "the audit log has Try again" audited rollout.retried "${retried}"
  echo "NOTE: proxy: the virtual IP did not answer for at most $(longest_dark "${since}") s"
}

scenario_agent() {
  local skipped row since
  skipped="$(audit_count rollout.skipped)" || return 1
  since="$(date +%s%3N)"
  step "the server's update" update_to v0.5.2 v0.5.3 || return 1
  step "the halt" wait_rollout v0.5.3 halted 2400 || { bad "the rollout to v0.5.3 halts"; return 1; }
  check "it halted at the swarm's agents" halted_at_the_swarm agent
  check "the first node only was changed" first_node_only v0.5.3
  check "the service rolled back by itself" rolled_back_by_itself v0.5.2
  check "all nodes are connected on the version before" until_true 240 swarm_agents_on v0.5.2
  read_rollout || return 1
  row="$(failed_row agent)"
  [ -n "${row}" ] || { bad "there is a failed row to skip"; return 1; }
  check "Skip and continue is taken" decided skip "${ADMIN_PW}" "${row}"
  step "the rest of the rollout" wait_rollout v0.5.3 "done" 1200 || { bad "the rollout to v0.5.3 is done"; return 1; }
  check "the rest is done" rest_is_done v0.5.3
  check "the swarm's agents count as skipped" swarm_rows_skipped
  check "the audit log has the skip" audited rollout.skipped "${skipped}"
  check "the skipped agents are still on their version after two more rounds" stays_skipped v0.5.2
  check "a route answers through the virtual IP" route_answers
  echo "NOTE: agent: the virtual IP did not answer for at most $(longest_dark "${since}") s"
}

scenario_end() {
  local ended since
  ended="$(audit_count rollout.ended)" || return 1
  since="$(date +%s%3N)"
  step "the server's update" update_to v0.5.3 v0.5.4 || return 1
  step "the halt" wait_rollout v0.5.4 halted 1800 || { bad "the rollout to v0.5.4 halts"; return 1; }
  check "it halted at the first environment's proxies" halted_at_the_swarm proxy
  push_nodes ingress-v0.5.4 "${REPOSITORY}-ingress:0.5.4" || { bad "the good proxy could not be put under the tag"; return 1; }
  read_rollout || return 1
  check "End is taken" decided end "${ADMIN_PW}"
  check "the page's route says ended" wait_rollout v0.5.4 ended 60
  check "the bell says ended" bell_has rollout_ended v0.5.4
  check "the audit log has the end" audited rollout.ended "${ended}"
  # Nothing is restarted here: it is the server's own loops that have to do it (D-50).
  check "the loops bring every proxy and every agent to v0.5.4" after_end_all_on v0.5.4
  note_volumes
  check "a route answers through the virtual IP" route_answers
  echo "NOTE: end: the virtual IP did not answer for at most $(longest_dark "${since}") s"
}

# explain prints what there is to see of a failed scenario: names and states, no log.
explain() {
  local n
  for n in "${NODES[@]}"; do
    echo "--- the containers of ${n}"
    ndocker "${n}" ps -a --filter "label=${MARK}=true" --format '{{.Names}} {{.Image}} {{.Status}}' | cut -c1-200 || true
  done
  read_rollout && echo "--- the rollout: $(answer .run.state) $(rows_now)"
  if [ -n "${ROLLOUT_LOG_DIR:-}" ]; then
    local dir="${ROLLOUT_LOG_DIR}/${SCENARIO}"
    mkdir -p "${dir}"
    redact <"${WORK}/helper.log" >"${dir}/helper.log" || true
    edocker logs "${SERVER}" 2>&1 | redact >"${dir}/server.log" || true
    echo "--- logs kept in ${dir}"
  fi
}

# one_scenario NAME returns 1 when the next one cannot go on.
one_scenario() {
  local began="${SECONDS}" rc=0
  SCENARIO="$1"
  SCENARIO_FAILURES=0
  echo "=== ${SCENARIO}"
  "scenario_${SCENARIO}" || rc=1
  echo "NOTE: ${SCENARIO} took $((SECONDS - began)) s"
  if [ "${rc}" = 0 ] && [ "${SCENARIO_FAILURES}" = 0 ]; then
    echo "PASS scenario ${SCENARIO}"
  else
    [ "${SCENARIO_FAILURES}" != 0 ] || bad "the scenario did not reach its end"
    explain
  fi
  SCENARIO=""
  return "${rc}"
}

# hosts_of_all prints the hosts file and the certificate folders of every node.
hosts_of_all() {
  local n
  for n in "${NODES[@]}"; do
    echo "== ${n}"
    on "${n}" 'cat /etc/hosts; find /etc/docker/certs.d 2>/dev/null | sort; ls -A /root | sort'
  done
}

# ---- the run ----

began="${SECONDS}"
PREPARED=yes
# What a stopped run left behind, with the label or in its record, goes first.
remove_all
PREPARED=""
OTHERS_BEFORE="$(others)"
picture "${WORK}/swarm.before"
hosts_of_all >"${WORK}/hosts.before"

if step "the preparation" prepare; then
  SCENARIO=install
  if step "the install" install; then
    SCENARIO=""
    for scenario in "${PICKED[@]}"; do
      one_scenario "${scenario}" || break
    done
  else
    bad "the install did not reach its end"
    explain
    SCENARIO=""
  fi
else
  bad "the preparation did not reach its end"
fi

# ---- nothing is left, and nothing else changed ----

remove_all
PREPARED=""
picture "${WORK}/swarm.after"
hosts_of_all >"${WORK}/hosts.after"
if cmp -s "${WORK}/swarm.before" "${WORK}/swarm.after" && cmp -s "${WORK}/hosts.before" "${WORK}/hosts.after"; then
  pass "the dev swarm is as before the run: containers, images, volumes, networks, services, secrets, nodes, hosts files and certificates"
else
  bad "the dev swarm is as before the run" "$(cat "${WORK}/swarm.before" "${WORK}/hosts.before" | diff - <(cat "${WORK}/swarm.after" "${WORK}/hosts.after") | grep '^[<>]' | head -n 8 | cut -c1-160 | tr '\n' ' ')"
fi
check "the other services are unchanged" test "$(others)" = "${OTHERS_BEFORE}"
left="$("${DOCKER}" ps -aq --filter "name=${PREFIX}" | tr '\n' ' ')"
check "no container of the script's is left on this machine" test -z "${left}"
echo "NOTE: the run took $((SECONDS - began)) s for: ${PICKED[*]}"

exec >&3 2>&1
wait "${TEE}" || true
check "no password or token is in the output" no_secret_in "${WORK}/output" "${WORK}/canaries"

if [ "${FAILURES}" -gt 0 ]; then
  echo "ROLLOUT FAIL"
  exit 1
fi
echo "ROLLOUT PASS"
