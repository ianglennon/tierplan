#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# SPDX-FileCopyrightText: 2026 The TierPlan Authors
#
# TierPlan's update of itself in all four install shapes on the dev swarm, forward and back (SELF-06,
# SELF-07; D-39, D-40): docker run, a compose project whose folder has a space in its name, a swarm
# service made by hand and the stack of docs/install-in-swarm.md with one more service in it. All of
# them on the first manager, one after another. For each the old version is installed, and then:
#
#   updated          the admin downloads and starts the update over the API. The new version runs,
#                    the image is named by its digest, everything else of the container or service is
#                    as before, and no change was accepted while it ran.
#   rolled back      a release that dies after its migration: the version and the data from just
#                    before are back. A service had no replica while its database was put back.
#   file corrected   compose and the stack. About and the bell say that the file names an older
#                    version. The line About proposes is put into the file, its commands are run as
#                    they are written, and the warning is gone.
#   back by hand     all but docker run. The helper is taken away in the middle of an update that
#                    fails, and the way back of docs/upgrade.md is run from the page, block by block.
#
# The compose and stack files have the same hash before and after every update and every way back.
#
# The images are builds of this tree with the tag selfupdatetest. On the first manager, and only
# there, a registry answers as ghcr.io: a certificate authority of its own under certs.d, the name
# in the node's hosts file, and the releases from a file that only a test build reads. The node is
# not cut off from outside. The environment that outlives each update as a witness is an agent on a
# throwaway engine of the script's own, so that the TierPlan under test never manages the swarm.
#
# One PASS or FAIL line per check. "PASS shape NAME: PART" only when every check of that part passed.
# The last line is "SELF-UPDATE SHAPES PASS", else "SELF-UPDATE SHAPES FAIL" and exit 1. No password,
# session or join token is printed or put on a command line, and the output is searched for them at
# the end.
#
# Everything it makes has the prefix tierplan-p53-shapes- and the label tierplan.ci.owner, and is removed on
# exit, also after an interrupt. It refuses to start when something with the prefix and without the
# label exists, and it never prunes. It holds the lock of install-shape-smoke, since both take port
# 7480 of the node. It asks the Docker of this machine only, and in it the four nodes of the dev
# swarm. The test releases file, the test registry and the witness engine are all it brings.
#
# Run it with `make self-update-shapes-smoke`, which builds the images. It needs the dev swarm
# (scripts/dev-swarm.sh up), Docker with buildx, curl, jq, openssl, python3 and the images registry:2,
# alpine:latest and docker:29-dind, which are pulled when they are not there. About 10 minutes after
# the build. It is not part of CI.
#
# Environment: OLD_IMAGE, GOOD_IMAGE and BAD_IMAGE (local tags of v0.5.0, v0.5.1 and v0.5.2, built
# with the tag selfupdatetest, the last with the fault "exit_ready"; required), AGENT_IMAGE (an agent
# of this tree stamped v0.5.0; required), SHAPES (default "docker_run compose swarm_service
# swarm_stack"), TIERPLAN_CI_OWNER (the label's value), SELF_UPDATE_LOG_DIR (when set, the logs of a
# failed part are kept there), SELF_UPDATE_DOCKER (the docker command, for the script's tests),
# INSTALL_SHAPE_LOCK (the lock file, default /tmp/tierplan-shape-smoke.lock).
set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/.."
# shellcheck source=scripts/self-update-lib.sh
. scripts/self-update-lib.sh

# The dev swarm is containers of this machine's Docker, whatever the shell is set to talk to.
unset DOCKER_HOST DOCKER_TLS_VERIFY DOCKER_CERT_PATH
export DOCKER_CONTEXT=default

DOCKER="${SELF_UPDATE_DOCKER:-docker}"
OWNER="${TIERPLAN_CI_OWNER:-local-$$}"
LABEL_KEY=tierplan.ci.owner
LABEL="${LABEL_KEY}=${OWNER}"
# What every image of a run is marked with, so that only those are removed from a node.
MARK=tierplan.p53
PREFIX=tierplan-p53-shapes-
M1=tierplan-dev-m1
NODES=(tierplan-dev-m1 tierplan-dev-m2 tierplan-dev-m3 tierplan-dev-w1)
SWARM_NETWORK=tierplan-dev-swarm
WITNESS="${PREFIX}witness"
WITNESS_IMAGE=docker:29-dind
REGISTRY_IMAGE=registry:2
ALPINE_IMAGE=alpine:latest
REGISTRY_NAME="${PREFIX}registry"
REPOSITORY=ghcr.io/ianglennon/tierplan
# The other service of the compose project and of the stack: an alpine of the run's own registry.
OTHER_IMAGE="${REPOSITORY}-p53-other:1"
ON_NODE="/root/${PREFIX}work"
COMPOSE_DIR="/root/${PREFIX}compose dir"
COMPOSE_FILE="${COMPOSE_DIR}/compose.yaml"
# Compose takes the folder's name for the project, without the space.
PROJECT="${PREFIX}composedir"
STACK="${PREFIX}stack"
STACK_FILE_ON_NODE="${ON_NODE}/stack.yml"
# The line the script adds to the node's hosts file, when the node has none for the name.
HOSTS_MARK='# tierplan-p53'
# Where the registry's certificate authority goes on the node. The file beside it says that the folder
# is the script's and names the folders above it that the script made.
CERTS_D=/etc/docker/certs.d/ghcr.io
CERTS_MARK="${CERTS_D}/tierplan-p53"
OLD_VERSION=v0.5.0
GOOD_VERSION=v0.5.1
BAD_VERSION=v0.5.2
LINE_TAG=0.5
IMAGE_VARIABLES=(OLD_IMAGE GOOD_IMAGE BAD_IMAGE AGENT_IMAGE)
ALL_SHAPES="docker_run compose swarm_service swarm_stack"
SHAPES="${SHAPES:-${ALL_SHAPES}}"

refuse() {
  echo "FAIL: $*"
  echo "SELF-UPDATE SHAPES FAIL"
  exit 1
}

# ---- what was asked for, and what is there ----

for shape in ${SHAPES}; do
  [[ " ${ALL_SHAPES} " == *" ${shape} "* ]] || refuse "there is no shape \"${shape}\""
done
for tool in "${DOCKER}" curl jq openssl python3 flock awk sed; do
  command -v "${tool}" >/dev/null || refuse "${tool} is required"
done
# Held until the script ends. Without it the removal of what a stopped run left would take the
# installs of a run that is still going.
LOCK="${INSTALL_SHAPE_LOCK:-/tmp/tierplan-shape-smoke.lock}"
exec 9>>"${LOCK}" || refuse "the lock file ${LOCK} cannot be opened"
flock -n 9 || refuse "another run of self-update-shapes-smoke or install-shape-smoke holds ${LOCK}; wait for it to end"
for variable in "${IMAGE_VARIABLES[@]}"; do
  [ -n "${!variable:-}" ] || refuse "set ${variable}; run make self-update-shapes-smoke"
  "${DOCKER}" image inspect "${!variable}" >/dev/null 2>&1 || refuse "the image ${!variable} is not built; run make self-update-shapes-smoke"
done
for n in "${NODES[@]}"; do
  [ "$("${DOCKER}" container inspect -f '{{index .Config.Labels "tierplan.dev-swarm"}} {{.State.Running}}' "${n}" 2>/dev/null || true)" = "true true" ] \
    || refuse "the dev swarm nodes are not running (${n}); run scripts/dev-swarm.sh up"
done

# ---- the node ----

ENGINE="${M1}"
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

foreign="$(
  for where in host "${M1}"; do
    unlabelled "${where}" ps -a --format '{{.Names}}' --filter "name=${PREFIX}"
    unlabelled "${where}" volume ls --format '{{.Name}}' --filter "name=${PREFIX}"
    unlabelled "${where}" network ls --format '{{.Name}}' --filter "name=${PREFIX}"
    unlabelled "${where}" images --format '{{.Repository}}:{{.Tag}}' --filter "reference=${PREFIX}*"
  done
  unlabelled "${M1}" service ls --format '{{.Name}}' --filter "name=${PREFIX}"
)"
[ -z "${foreign}" ] || refuse "something with the prefix ${PREFIX} is not this script's: $(tr '\n' ' ' <<<"${foreign}")"
foreign="$(comm -23 \
  <(ndocker "${M1}" images -q --no-trunc "${REPOSITORY}" | sort -u) \
  <(ndocker "${M1}" images -q --no-trunc --filter "label=${MARK}" | sort -u))"
[ -z "${foreign}" ] || refuse "${M1} has images of ${REPOSITORY} that are not this script's; they are left as they are"
foreign="$(comm -23 \
  <(ndocker "${M1}" images -q --no-trunc "${ALPINE_IMAGE}" | sort -u) \
  <(ndocker "${M1}" images -q --no-trunc --filter "label=${MARK}" | sort -u))"
[ -z "${foreign}" ] || refuse "${M1} has an image ${ALPINE_IMAGE} of its own, which the way back by hand would use; it is left as it is"
# The name may lead to the node itself already, which is where the registry of the run listens.
addresses="$(eng sh -c "grep -v '${HOSTS_MARK}\$' /etc/hosts | awk '\$1 !~ /^#/ { for (i = 2; i <= NF; i++) if (\$i == \"ghcr.io\") print \$1 }' | sort -u")"
[ -z "${addresses}" ] || [ "${addresses}" = 127.0.0.1 ] \
  || refuse "the hosts file of ${M1} leads ghcr.io to ${addresses//$'\n'/ }; the script does not change that"
eng sh -c "[ ! -e '${CERTS_D}' ] || [ -e '${CERTS_MARK}' ]" \
  || refuse "${M1} has certificates for ghcr.io under ${CERTS_D} that are not this script's; they are left as they are"
foreign="$(
  { ndocker "${M1}" ps --format '{{.Names}} {{.Ports}}'; ndocker "${M1}" service ls --format '{{.Name}} {{.Ports}}'; } \
    | grep -E ':(443|7480)->' | grep -v "^${PREFIX}" | awk '{print $1}' || true
)"
[ -z "${foreign}" ] || refuse "port 443 or 7480 of ${M1} is published by: $(tr '\n' ' ' <<<"${foreign}")"

# ---- state and clean-up ----

umask 077
WORK="$(mktemp -d)"
WITNESS_MADE=""
NODE_PREPARED=""
EVENTS_FOLLOWED=""
SERVER_HOST="$("${DOCKER}" container inspect -f "{{(index .NetworkSettings.Networks \"${SWARM_NETWORK}\").IPAddress}}" "${M1}")"
PORT=7480
RELEASES_DIR="${ON_NODE}/selfupdatetest"
CERT_DIR="${ON_NODE}/certs"
HELPER_LOG_FLAGS='-f -t'
# The read sent during an update: it must answer whether or not the witness's agent is connected.
WATCH_READ=/api/environments
# The image ID and the registry's digest of each version, by its tag without the v.
declare -A ID DIGEST
declare -A RUN_TAG=(
  [old]="${PREFIX}old:$$" [good]="${PREFIX}good:$$" [bad]="${PREFIX}bad:$$"
  [registry]="${PREFIX}registry:$$" [alpine]="${PREFIX}alpine:$$"
)

# others prints the helpers on the node that run an image of this run.
own_helpers() {
  local id
  for id in $(ndocker "${M1}" ps -aq --filter label=tierplan.role=update-helper); do
    [ "$(ndocker "${M1}" inspect -f "{{index .Config.Labels \"${MARK}\"}}" "${id}" 2>/dev/null || true)" != true ] || echo "${id}"
  done
}

# leftovers lists what of an install is still on the node.
leftovers() {
  ndocker "${M1}" service ls -q --filter "name=${PREFIX}" --filter "label=${LABEL_KEY}"
  ndocker "${M1}" ps -aq --filter "name=${PREFIX}" --filter "label=${LABEL_KEY}" | grep -vxF "${REGISTRY_ID:-none}" || true
  own_helpers
  ndocker "${M1}" volume ls -q --filter "name=${PREFIX}" --filter "label=${LABEL_KEY}"
  ndocker "${M1}" network ls -q --filter "name=${PREFIX}" --filter "label=${LABEL_KEY}"
}

# remove_install removes the stack, service, containers, volumes and networks of an install, each by
# its own name or ID. A network and a volume are freed a moment after their task is gone, so it asks
# until nothing is left.
remove_install() {
  local _ id stack
  events_stop
  stop_follower
  for stack in $(ndocker "${M1}" stack ls --format '{{.Name}}' 2>/dev/null | grep "^${PREFIX}" || true); do
    ndocker "${M1}" stack rm "${stack}" >/dev/null 2>&1 || true
  done
  for _ in $(seq 1 90); do
    for id in $(ndocker "${M1}" service ls -q --filter "name=${PREFIX}" --filter "label=${LABEL_KEY}" || true); do
      ndocker "${M1}" service rm "${id}" >/dev/null 2>&1 || true
    done
    for id in $(own_helpers) $(ndocker "${M1}" ps -aq --filter "name=${PREFIX}" --filter "label=${LABEL_KEY}" | grep -vxF "${REGISTRY_ID:-none}" || true); do
      ndocker "${M1}" rm -f -v "${id}" >/dev/null 2>&1 || true
    done
    for id in $(ndocker "${M1}" volume ls -q --filter "name=${PREFIX}" --filter "label=${LABEL_KEY}" || true); do
      ndocker "${M1}" volume rm "${id}" >/dev/null 2>&1 || true
    done
    for id in $(ndocker "${M1}" network ls -q --filter "name=${PREFIX}" --filter "label=${LABEL_KEY}" || true); do
      ndocker "${M1}" network rm "${id}" >/dev/null 2>&1 || true
    done
    [ -z "$(leftovers 2>/dev/null)" ] && break
    sleep 1
  done
  # The images of TierPlan go too: the next install has to download its update again.
  for id in $(ndocker "${M1}" images -q --no-trunc --filter "label=${MARK}" "${REPOSITORY}" | sort -u); do
    ndocker "${M1}" rmi -f "${id}" >/dev/null 2>&1 || true
  done
  [ -z "$(leftovers 2>/dev/null)" ] || {
    echo "FAIL: something of this script's could not be removed: $(leftovers 2>/dev/null | tr '\n' ' ')"
    return 1
  }
}

# hosts_without_ours takes the script's line out of the node's hosts file, which is a mount and so is
# written in place.
hosts_without_ours() {
  node_sh "grep -q '${HOSTS_MARK}\$' /etc/hosts || exit 0; grep -v '${HOSTS_MARK}\$' /etc/hosts >'${ON_NODE}.hosts'; cat '${ON_NODE}.hosts' >/etc/hosts; rm -f '${ON_NODE}.hosts'"
}

# remove_all removes everything of the script's, on the node and on this machine.
remove_all() {
  local id tag
  remove_install || true
  for id in $(ndocker "${M1}" ps -aq --filter "name=${PREFIX}" --filter "label=${LABEL_KEY}" || true); do
    ndocker "${M1}" rm -f -v "${id}" >/dev/null 2>&1 || true
  done
  REGISTRY_ID=""
  for id in $(ndocker "${M1}" images -q --no-trunc --filter "label=${MARK}" | sort -u); do
    ndocker "${M1}" rmi -f "${id}" >/dev/null 2>&1 || true
  done
  hosts_without_ours || true
  node_sh "[ -e '${CERTS_MARK}' ] || exit 0; made=\"\$(cat '${CERTS_MARK}')\"; rm -rf '${CERTS_D}'
    for d in \$made; do rmdir \"\$d\" 2>/dev/null || true; done" || true
  node_sh "rm -rf '${ON_NODE}' '${COMPOSE_DIR}'" || true
  "${DOCKER}" rm -f -v "${WITNESS}" >/dev/null 2>&1 || true
  WITNESS_MADE=""
  # Also the tags of a run that was stopped: the lock is held, so no other run uses them.
  for tag in $("${DOCKER}" images --format '{{.Repository}}:{{.Tag}}' --filter "label=${MARK}" --filter "label=${LABEL_KEY}" | grep "^${PREFIX}" || true); do
    "${DOCKER}" rmi "${tag}" >/dev/null 2>&1 || true
  done
}

cleanup() {
  set +e
  [ -z "${NODE_PREPARED}" ] || remove_all
  NODE_PREPARED=""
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
VIEWER_PW="$(openssl rand -hex 16)"
VALUE="value-$(openssl rand -hex 12)"
printf '%s\n%s\n' "${ADMIN_PW}" "${VIEWER_PW}" >"${WORK}/canaries"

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

# ---- the run's images, registry and witness ----

prepare_images() {
  local which source
  for source in "${REGISTRY_IMAGE}" "${ALPINE_IMAGE}" "${WITNESS_IMAGE}"; do
    "${DOCKER}" image inspect "${source}" >/dev/null 2>&1 || "${DOCKER}" pull -q "${source}" >/dev/null \
      || { bad "the image ${source} could not be pulled"; return 1; }
  done
  for which in old good bad registry alpine; do
    case "${which}" in
      old) source="${OLD_IMAGE}" ;;
      good) source="${GOOD_IMAGE}" ;;
      bad) source="${BAD_IMAGE}" ;;
      registry) source="${REGISTRY_IMAGE}" ;;
      alpine) source="${ALPINE_IMAGE}" ;;
    esac
    printf 'FROM %s\n' "${source}" \
      | "${DOCKER}" buildx build --builder default --load -q --label "${LABEL}" --label "${MARK}=true" -t "${RUN_TAG[${which}]}" - >/dev/null \
      || { bad "could not tag ${source} as ${RUN_TAG[${which}]}"; return 1; }
  done
  "${DOCKER}" save "${RUN_TAG[@]}" | eng_in docker load >/dev/null || { bad "could not load the images into ${M1}"; return 1; }
}

prepare_node() {
  NODE_PREPARED=yes
  node_sh "made=; [ -d /etc/docker/certs.d ] || made=/etc/docker/certs.d; [ -d /etc/docker ] || made=\"\$made /etc/docker\"
    mkdir -p '${ON_NODE}' '${COMPOSE_DIR}' '${CERTS_D}' && echo \"\$made\" >'${CERTS_MARK}'" || return 1
  prepare_images || return 1
  certificates || { bad "the registry's certificates could not be made"; return 1; }
  if [ -z "${addresses}" ]; then
    node_sh "echo '127.0.0.1 ghcr.io ${HOSTS_MARK}' >>/etc/hosts" || { bad "the hosts line could not be written"; return 1; }
  fi
  # Before anything is pushed: the name must lead to the node itself and nowhere else.
  [ "$(eng getent hosts ghcr.io | awk '{print $1}')" = 127.0.0.1 ] || { bad "ghcr.io does not lead to ${M1} itself"; return 1; }
  REGISTRY_ID="$(ndocker "${M1}" run -d --name "${REGISTRY_NAME}" --label "${LABEL}" -p 127.0.0.1:443:443 -v "${CERT_DIR}:/certs:ro" \
    -e REGISTRY_HTTP_ADDR=0.0.0.0:443 -e REGISTRY_HTTP_TLS_CERTIFICATE=/certs/registry.crt \
    -e REGISTRY_HTTP_TLS_KEY=/certs/registry.key "${RUN_TAG[registry]}")" || { bad "the registry could not be started"; return 1; }
  REGISTRY_ID="$(ndocker "${M1}" ps -q --filter "name=${REGISTRY_NAME}")"
  # The floating tag of the minor, which the lines that About proposes name.
  edocker tag "${RUN_TAG[good]}" "${REPOSITORY}:${LINE_TAG}" || return 1
  push "${REPOSITORY}:${LINE_TAG}" || { bad "the tag ${LINE_TAG} could not be pushed"; return 1; }
  edocker rmi "${REPOSITORY}:${LINE_TAG}" >/dev/null || return 1
  # shellcheck disable=SC2034
  local old="${RUN_TAG[old]}" good="${RUN_TAG[good]}" bad="${RUN_TAG[bad]}"
  publish old "${OLD_VERSION}" || { bad "${OLD_VERSION} could not be pushed to the registry"; return 1; }
  publish good "${GOOD_VERSION}" || { bad "${GOOD_VERSION} could not be pushed to the registry"; return 1; }
  publish bad "${BAD_VERSION}" || { bad "${BAD_VERSION} could not be pushed to the registry"; return 1; }
  edocker tag "${RUN_TAG[alpine]}" "${OTHER_IMAGE}" || return 1
  push "${OTHER_IMAGE}" || { bad "the image of the other service could not be pushed"; return 1; }
  edocker rmi "${OTHER_IMAGE}" >/dev/null || return 1
  # The way back by hand runs "alpine", as the guide writes it.
  edocker tag "${RUN_TAG[alpine]}" "${ALPINE_IMAGE}" || return 1
  pass "the registry answers as ghcr.io on ${M1} (engine $(edocker version -f '{{.Server.Version}}'))"
}

push() {
  local _
  for _ in $(seq 1 30); do
    edocker push "$1" >/dev/null 2>&1 && return 0
    sleep 1
  done
  return 1
}

wdocker() { "${DOCKER}" exec "${WITNESS}" docker "$@" </dev/null; }

witness_up() {
  local _
  "${DOCKER}" run -d --privileged --tmpfs /run:exec --name "${WITNESS}" --label "${LABEL}" --network "${SWARM_NETWORK}" \
    -e DOCKER_TLS_CERTDIR= "${WITNESS_IMAGE}" >/dev/null || return 1
  WITNESS_MADE=yes
  for _ in $(seq 1 90); do
    wdocker info >/dev/null 2>&1 && break
    sleep 1
  done
  "${DOCKER}" save "${AGENT_IMAGE}" | "${DOCKER}" exec -i "${WITNESS}" docker load >/dev/null
}

# witness_rows makes what has to outlive the updates of one install: an environment with its agent on
# the witness engine, a stack in it, a job, and a user without any rights.
witness_rows() {
  local id state="" image token url _
  for id in $(wdocker ps -aq); do wdocker rm -f -v "${id}" >/dev/null; done
  for id in $(wdocker volume ls -q); do wdocker volume rm "${id}" >/dev/null; done
  api PATCH /api/settings "$(jq -cn --arg url "https://${SERVER_HOST}:7480" '{agentUrl: $url}')"
  [ "${CODE}" = 200 ] || { ROWS_FAILED="the agent URL: ${CODE} $(answer '.type // .title')"; return 1; }
  api POST /api/environments '{"kind":"agent","name":"witness"}'
  [ "${CODE}" = 201 ] || { ROWS_FAILED="the environment: ${CODE} $(answer '.type // .title')"; return 1; }
  ENV_ID="$(answer .id)"
  image="$(answer .install.image)"
  answer .install.joinToken >>"${WORK}/canaries"
  wdocker tag "${AGENT_IMAGE}" "${image}" || { ROWS_FAILED="the agent's image could not be tagged ${image}"; return 1; }
  # The command holds the join token: it goes on standard input, and nothing of it is printed.
  answer .install.standalone.command | "${DOCKER}" exec -i "${WITNESS}" sh >/dev/null 2>&1 \
    || { ROWS_FAILED="the install command of the agent failed"; return 1; }
  api PATCH "/api/env/${ENV_ID}" '{"autoUpdate":false}'
  [ "${CODE}" = 200 ] || { ROWS_FAILED="autoUpdate: ${CODE} $(answer '.type // .title')"; return 1; }
  env_online || { ROWS_FAILED="the witness environment did not come online"; return 1; }
  make_stack kept-stack || { ROWS_FAILED="the stack: ${CODE} $(answer '.type // .title')"; return 1; }
  # A pull that cannot work makes a job without reaching any registry.
  api POST "/api/env/${ENV_ID}/images/pull" '{"ref":"localhost:1/none:latest"}'
  JOB="$(answer .jobId)"
  [ -n "${JOB}" ] && [ "${JOB}" != null ] || { ROWS_FAILED="the job: ${CODE} $(answer '.type // .title')"; return 1; }
  for _ in $(seq 1 60); do
    api GET "/api/jobs/${JOB}"
    state="$(answer .state)"
    case "${state}" in
      "" | null | running) sleep 1 ;;
      *) break ;;
    esac
  done
  JOB_STATE="${state}"
  api POST /api/users '{"username":"viewer"}'
  [ "${CODE}" = 201 ] || { ROWS_FAILED="the second user: ${CODE} $(answer '.type // .title')"; return 1; }
  url="$(answer .link.url)"
  token="${url##*#token=}"
  api POST /api/invite/accept "$(T="${token}" P="${VIEWER_PW}" jq -cn '{token: env.T, password: env.P}')"
  [[ "${CODE}" == 2?? ]] || { ROWS_FAILED="the second user's password: ${CODE} $(answer '.type // .title')"; return 1; }
  # The invite signs the user in, so the admin signs in again.
  sign_in || { ROWS_FAILED="the admin could not sign in again"; return 1; }
}

env_online() {
  local _
  for _ in $(seq 1 180); do
    api GET /api/environments
    [ "${CODE}" = 200 ] && [ "$(answer ".items[] | select(.id == \"${ENV_ID}\") | .status.state")" = online ] && return 0
    sleep 1
  done
  echo "  status ${CODE}, $(answer '[.items[] | .status] | tojson' | cut -c1-300)"
  return 1
}

make_stack() {
  api POST "/api/env/${ENV_ID}/stacks" "{\"name\":\"$1\",\"compose\":\"services:\\n  web:\\n    image: nginx:alpine\\n\"}"
  [ "${CODE}" = 201 ]
}

# ---- the four installs ----

SHAPE=""
SERVICE=""

is_service() { [[ "${SHAPE}" == swarm_* ]]; }
has_file() { [ "${SHAPE}" = compose ] || [ "${SHAPE}" = swarm_stack ]; }

# server_name is the running container of the server: a task's has another name after every update.
server_name() {
  case "${SHAPE}" in
    docker_run) echo "${PREFIX}run" ;;
    compose) echo "${PREFIX}compose" ;;
    *) ndocker "${M1}" ps -q --no-trunc --filter "label=com.docker.swarm.service.name=${SERVICE}" --filter status=running | head -n 1 ;;
  esac
}

install_docker_run() {
  VOLUME="${PREFIX}run-data"
  ndocker "${M1}" volume create --label "${LABEL}" "${VOLUME}" >/dev/null || return 1
  # The documented command (README.md) with the test's releases and a variable of the owner's.
  ndocker "${M1}" run -d --name "${PREFIX}run" --label "${LABEL}" --restart unless-stopped \
    -p 7480:7480 \
    -v "${VOLUME}:/data" \
    -v "${SOCKET}:${SOCKET}" \
    -v /proc/1/net/route:/host/route:ro \
    -v "${RELEASES_DIR}:/selfupdatetest:ro" \
    -e "SELF_UPDATE_TEST_MARKER=${VALUE}" \
    "${REPOSITORY}:${OLD_VERSION#v}" >/dev/null
}

# The file of the README, naming the old version exactly, with its digest, and one more service.
install_compose() {
  VOLUME="${PROJECT}_tierplan-data"
  eng_in sh -c 'cat >"$1"' sh "${COMPOSE_FILE}" <<EOF
services:
  tierplan:
    image: ${REPOSITORY}:${OLD_VERSION#v}@${DIGEST[${OLD_VERSION#v}]}
    container_name: ${PREFIX}compose
    restart: unless-stopped
    ports:
      - "7480:7480"
    volumes:
      - tierplan-data:/data
      - ${SOCKET}:${SOCKET}
      - /proc/1/net/route:/host/route:ro  # optional, see above
      - ${RELEASES_DIR}:/selfupdatetest:ro
    environment:
      - SELF_UPDATE_TEST_MARKER=${VALUE}
    labels:
      ${LABEL_KEY}: "${OWNER}"
  other:
    image: ${OTHER_IMAGE}
    command: ["sleep", "infinity"]
    restart: unless-stopped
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
  node_sh "cd '${COMPOSE_DIR}' && docker compose up -d" >/dev/null 2>&1
}

# A service made with docker service create, with labels and update settings of its owner's that
# differ from those of the switch.
install_swarm_service() {
  SERVICE="${PREFIX}svc"
  VOLUME="${PREFIX}svc-data"
  ndocker "${M1}" service create --quiet --detach --name "${SERVICE}" --replicas 1 --constraint "node.hostname==${M1}" \
    --publish published=7480,target=7480,mode=host \
    --mount "type=volume,source=${VOLUME},target=/data,volume-label=${LABEL}" \
    --mount "type=bind,source=${SOCKET},target=${SOCKET}" \
    --mount "type=bind,source=${RELEASES_DIR},target=/selfupdatetest,readonly" \
    --label "${LABEL}" --label com.example.owner=me \
    --container-label "${LABEL}" --container-label com.example.mine=yes \
    --env "SELF_UPDATE_TEST_MARKER=${VALUE}" \
    --update-order start-first --update-parallelism 2 --update-failure-action continue --update-delay 3s \
    --stop-grace-period 30s \
    "${REPOSITORY}:${OLD_VERSION#v}" >/dev/null
}

# The stack file of docs/install-in-swarm.md for this node, with the old version, the test's releases,
# a variable and a failure action of the owner's, the script's labels and one more service.
install_swarm_stack() {
  SERVICE="${STACK}_tierplan"
  VOLUME="${STACK}_tierplan-data"
  awk '/^## The stack file/ {s=1} s && /^```yaml$/ {y=1; next} y && /^```$/ {exit} y' docs/install-in-swarm.md \
    | awk -v image="${REPOSITORY}:${OLD_VERSION#v}" -v node="${M1}" -v value="${VALUE}" -v releases="${RELEASES_DIR}" \
      -v label="${LABEL_KEY}: \"${OWNER}\"" -v other="${OTHER_IMAGE}" '
      /^    image: / { print "    image: " image; print "    environment:"; print "      - SELF_UPDATE_TEST_MARKER=" value
                       print "    labels:"; print "      " label; next }
      /- \/var\/run\/docker\.sock:/ { print; print "      - " releases ":/selfupdatetest:ro"; next }
      /node\.hostname == / { sub(/NODE-HOSTNAME/, node); print; next }
      /parallelism: 1$/ { print; print "        failure_action: rollback"; next }
      /^    deploy:$/ { print; print "      labels:"; print "        " label; next }
      /^volumes:$/ {
        print "  other:"; print "    image: " other; print "    command: [\"sleep\", \"infinity\"]"
        print "    labels:"; print "      " label
        print "    deploy:"; print "      labels:"; print "        " label
        print "      placement:"; print "        constraints:"; print "          - node.hostname == " node
        print ""; print "networks:"; print "  default:"; print "    labels:"; print "      " label; print ""
      }
      /^  tierplan-data:$/ { print; print "    labels:"; print "      " label; next }
      { print }
    ' >"${WORK}/stack.yml"
  grep -q "image: ${REPOSITORY}:${OLD_VERSION#v}\$" "${WORK}/stack.yml" && grep -q "node.hostname == ${M1}\$" "${WORK}/stack.yml" \
    && grep -q "failure_action: rollback" "${WORK}/stack.yml" \
    || { echo "  the stack file of docs/install-in-swarm.md has not the lines to replace"; return 1; }
  eng_in sh -c 'cat >"$1"' sh "${STACK_FILE_ON_NODE}" <"${WORK}/stack.yml"
  ndocker "${M1}" stack deploy -c "${STACK_FILE_ON_NODE}" "${STACK}" >/dev/null
}

# start_again starts the server anew. The agent URL adds a name to the server's own certificate, which
# is signed again, with the same key, at the next start; without this the update would be that start,
# and curl, which holds the certificate of before, would see nothing of the update from then on.
start_again() {
  case "${SHAPE}" in
    docker_run | compose) edocker restart -t 30 "$(server_name)" >/dev/null || return 1 ;;
    *) ndocker "${M1}" service scale "${SERVICE}=0" >/dev/null && ndocker "${M1}" service scale "${SERVICE}=1" >/dev/null || return 1 ;;
  esac
  local _
  for _ in $(seq 1 120); do
    NAME="$(server_name)"
    [ -z "${NAME}" ] || break
    sleep 1
  done
  server_up
}

# ---- what is looked at ----

# file_sum is the hash of the compose or stack file on the node, "none" for a shape without one.
file_sum() {
  case "${SHAPE}" in
    compose) eng sha256sum "${COMPOSE_FILE}" | cut -d' ' -f1 ;;
    swarm_stack) eng sha256sum "${STACK_FILE_ON_NODE}" | cut -d' ' -f1 ;;
    *) echo none ;;
  esac
}

file_unchanged() {
  local now
  now="$(file_sum)" || return 1
  [ -n "${now}" ] && [ "${now}" = "$1" ] && return 0
  echo "  the file has ${now}, before $1"
  return 1
}

spec_of() { ndocker "${M1}" service inspect --format '{{json .Spec}}' "$1" | jq -S -c .; }
version_index() { ndocker "${M1}" service inspect --format '{{.Version.Index}}' "$1"; }

# settings_now prints what a person chose about the server: of a service its spec without the image,
# of a container what the library compares, without the label that the update writes for compose.
settings_now() {
  if is_service; then
    spec_of "${SERVICE}" | jq -S 'del(.TaskTemplate.ContainerSpec.Image)'
  else
    inspect "$(server_name)" | settings | jq -S 'del(.labels["tierplan.selfupdate.file-image"])'
  fi
}

# take_before keeps what there is just before an update.
take_before() {
  NAME="$(server_name)"
  OLD_CONTAINER="$(inspect "${NAME}" | jq -r .Id)" || return 1
  REFERENCE_BEFORE="$(inspect "${NAME}" | jq -r .Config.Image)" || return 1
  settings_now >"${WORK}/before.json" || return 1
  SUM_BEFORE="$(file_sum)" || return 1
  if is_service; then
    SPEC_BEFORE="$(spec_of "${SERVICE}")" || return 1
  fi
  if [ "${SHAPE}" = swarm_stack ]; then
    OTHER_BEFORE="$(version_index "${STACK}_other")" || return 1
  fi
}

settings_as_before() {
  settings_now >"${WORK}/after.json" || return 1
  local differ
  differ="$(jq -rn --slurpfile a "${WORK}/before.json" --slurpfile b "${WORK}/after.json" \
    '[($a[0] | keys[]) | select($a[0][.] != $b[0][.])] | join(" ")')" || return 1
  [ -s "${WORK}/after.json" ] && [ -z "${differ}" ] || {
    echo "  differs: ${differ}"
    return 1
  }
}

other_service_untouched() {
  local now
  now="$(version_index "${STACK}_other")" || return 1
  [ "${now}" = "${OTHER_BEFORE}" ] && return 0
  echo "  the other service has the version index ${now}, before ${OTHER_BEFORE}"
  return 1
}

# one_tierplan: one running container has the data, no helper is left and, of a service, it has one
# replica.
one_tierplan() {
  local running helpers replicas=1
  running="$(ndocker "${M1}" ps -q --filter "volume=${VOLUME}" | grep -c . || true)"
  helpers="$(ndocker "${M1}" ps -aq --filter label=tierplan.role=update-helper | grep -c . || true)"
  if is_service; then
    replicas="$(ndocker "${M1}" service inspect --format '{{.Spec.Mode.Replicated.Replicas}}' "${SERVICE}")"
  fi
  [ "${running}" = 1 ] && [ "${helpers}" = 0 ] && [ "${replicas}" = 1 ] && return 0
  echo "  ${running} containers run on the data, ${helpers} helpers, ${replicas} replicas"
  return 1
}

# named_by_digest VERSION: the server's container, and of a service its spec, name the image of
# VERSION with the pushed digest.
named_by_digest() {
  local want="${REPOSITORY}:${1#v}@${DIGEST[${1#v}]}" is spec
  is="$(inspect "$(server_name)" | jq -r .Config.Image)" || return 1
  spec="${want}"
  if is_service; then
    spec="$(spec_of "${SERVICE}" | jq -r .TaskTemplate.ContainerSpec.Image)" || return 1
  fi
  [ "${is}" = "${want}" ] && [ "${spec}" = "${want}" ] && return 0
  echo "  the container names ${is}, the spec ${spec}, want ${want}"
  return 1
}

reference_as_before() {
  local is
  is="$(inspect "$(server_name)" | jq -r .Config.Image)" || return 1
  [ "${is}" = "${REFERENCE_BEFORE}" ] && return 0
  echo "  the container names ${is}, before ${REFERENCE_BEFORE}"
  return 1
}

# It passes only when the folder was read and the value is in none of its files: grep's "no match" and no other status.
no_value_in_the_exchange_folder() {
  # shellcheck disable=SC2016
  printf '%s\n' "${VALUE}" | eng_in sh -c '[ -f "$1/result.json" ] || exit 2; grep -rqF -f - "$1"; [ $? -eq 1 ]' sh "${FOLDER}"
}

# viewer_sees_nothing signs a user without any role in: the bell is refused to them, or has no entry
# of the file.
viewer_sees_nothing() {
  local body
  cp "${WORK}/jar" "${WORK}/jar.admin"
  local admin_csrf="${CSRF}" ok=1
  rm -f "${WORK}/jar"
  CSRF=""
  body="$(P="${VIEWER_PW}" jq -cn '{username: "viewer", password: env.P}')"
  api POST /api/auth/login "${body}"
  if [ "${CODE}" = 200 ]; then
    CSRF="$(answer .csrfToken)"
    api GET /api/warnings
    if [ "${CODE}" = 403 ] || { [ "${CODE}" = 200 ] && jq -e 'all(.items[]; .id != "file_outdated")' "${WORK}/api.out" >/dev/null; }; then
      ok=0
      echo "NOTE: ${SCENARIO}: the bell answers a user without any role with ${CODE}"
    fi
  fi
  [ "${ok}" = 0 ] || echo "  status ${CODE}, $(answer '[.items[]? | .id] | tojson' | cut -c1-300)"
  mv "${WORK}/jar.admin" "${WORK}/jar"
  CSRF="${admin_csrf}"
  return "${ok}"
}

witnesses() {
  check "the admin's session from before is still signed in" still_signed_in
  check "the admin signs in again" sign_in
  check "the witness environment is there" has_environment
  check "the witness environment is online again" env_online
  check "the stack from before is there" has_stack kept-stack
  check "the job from before is there" has_job
}

# after_end VERSION: what holds after either end.
after_end() {
  NAME="$(server_name)"
  check "TierPlan holds no change any more" holds_no_more
  check "there is one TierPlan and no helper" one_tierplan
  check "it is $1" is_version "$1"
  check "the published port answers as $1" port_answers_as "$1"
  check "the settings are those from before" settings_as_before
  witnesses
  check "no value of the server's variables is in the update folder" no_value_in_the_exchange_folder
  [ "${SHAPE}" != swarm_stack ] || check "the other service of the stack has the same version index" other_service_untouched
  ! has_file || check "the file has the same hash as before" file_unchanged "${SUM_BEFORE}"
}

# to_the_start VERSION is everything from the check to the start: it returns 1 when it cannot go on.
to_the_start() {
  check "the check finds $1" offered "$1"
  check "the button's field says show" button_shows
  check "the download job ends done" downloads "$1"
  check "every readiness check passes" all_checks_pass
  take_before || { bad "what there is before the update could not be read"; return 1; }
  post_start || { bad "the start was not accepted"; return 1; }
  pass "the start answered 202"
  follow_helper
}

# events_follow keeps what swarm says of the service, with the node's times, until events_stop.
events_follow() {
  events_stop
  : >"${WORK}/events"
  # shellcheck disable=SC2016
  "${DOCKER}" exec "${ENGINE}" sh -c 'echo $$ >"$1/events.pid"; exec docker events --filter type=service --filter "service=$2" --format "{{.TimeNano}} {{json .Actor.Attributes}}"' \
    sh "${ON_NODE}" "${SERVICE}" >>"${WORK}/events" 2>/dev/null </dev/null &
  EVENTS_FOLLOWED=$!
}

events_stop() {
  [ -n "${EVENTS_FOLLOWED}" ] || return 0
  node_sh "[ ! -f '${ON_NODE}/events.pid' ] || kill \"\$(cat '${ON_NODE}/events.pid')\" 2>/dev/null; rm -f '${ON_NODE}/events.pid'" || true
  wait "${EVENTS_FOLLOWED}" 2>/dev/null || true
  EVENTS_FOLLOWED=""
}

# replicas_set FILTER prints when swarm said of the service that its replicas changed as FILTER says.
replicas_set() {
  jq -Rr "index(\" \") as \$i | .[0:\$i] as \$at | .[\$i + 1:] | fromjson | select($1) | \$at" "${WORK}/events" | head -n 1
}

# no_replica_while_restored: the helper began to put the database back only after swarm had been told
# to run no task, and gave the service a task again only after that. The times are the node's.
no_replica_while_restored() {
  local zero one began done_
  events_stop
  zero="$(replicas_set '.["replicas.new"] == "0"')"
  one="$(replicas_set '.["replicas.old"] == "0" and .["replicas.new"] == "1"')"
  began="$(grep -F '"step":"db_restored"' "${WORK}/helper.log" | head -n 1 | cut -d' ' -f1)"
  done_="$(grep -F 'the data is put back' "${WORK}/helper.log" | head -n 1 | cut -d' ' -f1)"
  [ -n "${zero}" ] && [ -n "${one}" ] && [ -n "${began}" ] && [ -n "${done_}" ] \
    && [ "${zero}" -lt "$(date -d "${began}" +%s%N)" ] && [ "$(date -d "${done_}" +%s%N)" -lt "${one}" ] && {
    echo "NOTE: ${SCENARIO}: no replica at $(date -u -d "@$((zero / 1000000000))" +%T), the restore began at ${began:11:12} and ended at ${done_:11:12}, one replica at $(date -u -d "@$((one / 1000000000))" +%T)"
    return 0
  }
  echo "  no replica at ${zero:-never}, restore begun ${began:-never}, ended ${done_:-never}, one replica at ${one:-never}"
  return 1
}

swarms_error_is_in_the_answer() {
  api GET /api/settings/self-update/log
  [ "${CODE}" = 200 ] && [ -n "$(answer .taskError)" ] && [ "$(answer .taskError)" != null ] && {
    echo "NOTE: ${SCENARIO}: swarm's error is \"$(answer .taskError | head -c 120)\""
    return 0
  }
  echo "  status ${CODE}, taskError $(answer .taskError | head -c 200)"
  return 1
}

# the_data_is_the_old_one looks at a copy of the database of the running server: nothing of the
# failed version's migration.
the_data_is_the_old_one() {
  local now
  now="$(database)" || return 1
  [ "${now%% *}" != "${FAULT_SCHEMA}" ] && [ "${now##* }" = 0 ] && return 0
  echo "  schema version and tables of the fault: ${now}"
  return 1
}

# ---- the parts of a shape ----

part_updated() {
  to_the_start "${GOOD_VERSION}" || return 1
  watch_update "${SHAPE}-updated"
  check "the helper removed itself" wait_helper_gone
  check "the result is updated" result_is updated ""
  check "the witness environment is online again" env_online
  nothing_was_accepted "${SHAPE}-updated"
  after_end "${GOOD_VERSION}"
  check "the image is named by its digest" named_by_digest "${GOOD_VERSION}"
  if ! is_service; then
    check "it is a new container" other_container "$(inspect "${NAME}")"
    check "it runs and was not restarted" runs_unrestarted "$(inspect "${NAME}")"
  fi
  check "the state route says updated" state_says updated "${OLD_VERSION}" "${GOOD_VERSION}" '.reason == "" and .dataRestored == false'
  check "the snapshot file is there" the_snapshot_is_there "${OLD_VERSION}"
  check "the bell says updated" bell_says updated
  check "a change is accepted" changes_work_again "${SHAPE}-updated"
  if ! has_file; then
    check "the install answer names no file" install_names_no_file
    check "the bell has no entry of a file" bell_has_no_file
  fi
}

part_rolled_back() {
  releases "${OLD_VERSION}" "${GOOD_VERSION}" "${BAD_VERSION}" || { bad "the file of releases could not be written"; return 1; }
  check "a stack is made just before the start" make_stack just-before
  ! is_service || events_follow
  to_the_start "${BAD_VERSION}" || return 1
  watch_update "${SHAPE}-rolled"
  check "the helper removed itself" wait_helper_gone
  check "the result is rolled_back with exited or restarted" result_is rolled_back '^(exited|restarted)$'
  echo "NOTE: ${SCENARIO}: the reason is $(jq -r .reason <<<"${RESULT:-null}")"
  check "the witness environment is online again" env_online
  nothing_was_accepted "${SHAPE}-rolled"
  after_end "${GOOD_VERSION}"
  check "the image is the one it was, as it was named" reference_as_before
  if is_service; then
    check "the service's spec is the one from before" test "$(spec_of "${SERVICE}")" = "${SPEC_BEFORE}"
    check "the service had no replica while the database was put back" no_replica_while_restored
    check "swarm's error of the failed task is in the answer" swarms_error_is_in_the_answer
  else
    check "it is the old container" same_container "$(inspect "${NAME}")"
  fi
  check "the stack of just before is there" has_stack just-before
  check "the state route says rolled_back, with the data put back" state_says rolled_back "${GOOD_VERSION}" "${BAD_VERSION}" \
    '.dataRestored == true and .hasLog == true and (.reason | test("^(exited|restarted)$"))'
  check "the log route gives lines of the failed version, which had migrated" log_is_shown
  check "the database has nothing of the failed version's migration" the_data_is_the_old_one
  check "the bell warns of the rollback" bell_says rolled_back
  check "a change is accepted" changes_work_again "${SHAPE}-rolled"
}

# ---- the file that names an older version ----

install_answer() {
  api GET /api/settings/install
  [ "${CODE}" = 200 ] && cp "${WORK}/api.out" "${WORK}/install.json"
}

# file_says STATE NAMED: the install answer's fileImage.
file_says() {
  install_answer || return 1
  jq -e --arg s "$1" --arg n "$2" --arg k "$([ "${SHAPE}" = compose ] && echo compose || echo stack)" \
    '.fileImage.kind == $k and .fileImage.state == $s and .fileImage.named == $n' "${WORK}/install.json" >/dev/null && return 0
  echo "  status ${CODE}, fileImage $(jq -c '.fileImage' "${WORK}/install.json" | cut -c1-400)"
  return 1
}

install_names_no_file() { install_answer && jq -e '.fileImage == null' "${WORK}/install.json" >/dev/null; }

# The install answer is read first: the bell is answered from what was last read.
bell_has_no_file() {
  install_answer || return 1
  api GET /api/warnings
  [ "${CODE}" = 200 ] && jq -e 'all(.items[]; .id != "file_outdated")' "${WORK}/api.out" >/dev/null && return 0
  echo "  status ${CODE}, $(answer '[.items[] | {id, file}] | tojson' | cut -c1-300)"
  return 1
}

bell_warns_of_the_file() {
  api GET /api/warnings
  [ "${CODE}" = 200 ] && jq -e --arg n "${OLD_VERSION#v}" --arg k "$([ "${SHAPE}" = compose ] && echo compose || echo stack)" \
    '[.items[] | select(.id == "file_outdated") | .file | select(.kind == $k and .state == "older" and .named == $n)] | length == 1' \
    "${WORK}/api.out" >/dev/null && return 0
  echo "  status ${CODE}, $(answer '[.items[] | {id, file}] | tojson' | cut -c1-300)"
  return 1
}

# older_says_it_is_the_file starts the older image by hand on a copy of the data that a newer TierPlan
# has migrated, and reads its log. The builds of this run have one schema, so the copy is given one
# version more.
older_says_it_is_the_file() {
  local volume="${PREFIX}older-data" name="${PREFIX}older" mount rc=1 _
  ndocker "${M1}" volume create --label "${LABEL}" "${volume}" >/dev/null || return 1
  ndocker "${M1}" run --rm --label "${LABEL}" -v "${VOLUME}:/from:ro" -v "${volume}:/to" "${ALPINE_IMAGE}" \
    sh -c 'cp -a /from/. /to/ && rm -rf /to/selfupdate /to/backups /to/tierplan.db-shm' || return 1
  mount="$(edocker volume inspect -f '{{.Mountpoint}}' "${volume}")" || return 1
  rm -rf "${WORK}/older"
  mkdir "${WORK}/older"
  eng cat "${mount}/tierplan.db" >"${WORK}/older/tierplan.db" || return 1
  if eng test -s "${mount}/tierplan.db-wal"; then
    eng cat "${mount}/tierplan.db-wal" >"${WORK}/older/tierplan.db-wal" || return 1
  fi
  python3 -I -c '
import sqlite3, sys
db = sqlite3.connect(sys.argv[1])
db.execute("PRAGMA journal_mode=DELETE")
db.execute("INSERT INTO goose_db_version (version_id, is_applied) VALUES (?, 1)", (int(sys.argv[2]),))
db.commit()
db.close()
' "${WORK}/older/tierplan.db" "${FAULT_SCHEMA}" || return 1
  # Written into the file that is there, which keeps its owner.
  eng_in sh -c 'cat >"$1/tierplan.db" && rm -f "$1/tierplan.db-wal"' sh "${mount}" <"${WORK}/older/tierplan.db" || return 1
  ndocker "${M1}" run -d --name "${name}" --label "${LABEL}" -v "${volume}:/data" \
    "${REPOSITORY}@${DIGEST[${OLD_VERSION#v}]}" >/dev/null || return 1
  for _ in $(seq 1 90); do
    [ "$(ndocker "${M1}" inspect -f '{{.State.Running}}' "${name}")" = false ] && break
    sleep 1
  done
  ndocker "${M1}" logs "${name}" >"${WORK}/older.log" 2>&1 || true
  if grep -qF 'the database schema is newer than this TierPlan version' "${WORK}/older.log" \
    && grep -qF 'that file probably names an older version' "${WORK}/older.log" \
    && grep -qF 'docs/upgrade.md#when-your-file-names-an-older-version' "${WORK}/older.log"; then
    rc=0
  else
    echo "  the older image's log ends: $(tail -n 2 "${WORK}/older.log" | redact | cut -c1-300 | tr '\n' ' ')"
  fi
  ndocker "${M1}" rm -f "${name}" >/dev/null || rc=1
  ndocker "${M1}" volume rm "${volume}" >/dev/null || rc=1
  return "${rc}"
}

# write_image_line LINE puts LINE where the image line of TierPlan's service is in the file.
write_image_line() {
  local file="${COMPOSE_FILE}"
  [ "${SHAPE}" = compose ] || file="${STACK_FILE_ON_NODE}"
  # shellcheck disable=SC2016
  eng sh -c 'sed "s|^\( *\)image: ghcr\.io/ianglennon/tierplan[:@].*\$|\1$2|" "$1" >"$1.new" && cat "$1.new" >"$1" && rm "$1.new" && grep -qF -- "$2" "$1"' \
    sh "${file}" "$1"
}

# run_the_steps runs the commands of the install answer that was kept, as they are written. STACK_FILE
# stands for the path of the file, as the page says.
run_the_steps() {
  local n i command kind
  n="$(jq '.fileImage.steps | length' "${WORK}/answer.json")"
  [ "${n}" -gt 0 ] || { echo "  the answer has no command"; return 1; }
  for ((i = 0; i < n; i++)); do
    kind="$(jq -r ".fileImage.steps[${i}].kind" "${WORK}/answer.json")"
    command="$(jq -r ".fileImage.steps[${i}].command" "${WORK}/answer.json")"
    command="${command//STACK_FILE/${STACK_FILE_ON_NODE}}"
    echo "NOTE: ${SCENARIO}: ${kind}: ${command}"
    printf '%s\n' "${command}" | eng_in sh >"${WORK}/step.log" 2>&1 \
      || { echo "  ${kind} failed: $(tail -n 3 "${WORK}/step.log" | cut -c1-300 | tr '\n' ' ')"; return 1; }
  done
}

# server_id is what changes when TierPlan is started anew: the container and when it started.
server_id() { inspect "$(server_name)" | jq -r '"\(.Id) \(.State.StartedAt)"'; }

# starts_since TIME counts the containers of TierPlan's service that were started since TIME.
starts_since() {
  local filter="label=com.docker.compose.service=tierplan"
  ! is_service || filter="label=com.docker.swarm.service.name=${SERVICE}"
  sleep 1
  edocker events --since "$1" --until "$(eng date +%s)" --filter type=container --filter event=start --filter "${filter}" --format '{{.Actor.ID}}' | grep -c . || true
}

# runs_reference REFERENCE waits for TierPlan's container to be made from REFERENCE, which swarm may
# have added a digest to, and to answer.
runs_reference() {
  local _ is=""
  for _ in $(seq 1 180); do
    NAME="$(server_name)"
    if [ -n "${NAME}" ]; then
      is="$(inspect "${NAME}" | jq -r 'select(.State.Running) | .Config.Image' 2>/dev/null || true)"
      [[ "${is}" != "$1" && "${is}" != "$1@"* ]] || break
    fi
    sleep 1
  done
  [[ "${is}" == "$1" || "${is}" == "$1@"* ]] || { echo "  TierPlan's container is made from ${is:-nothing}, want $1"; return 1; }
  holds_no_more
}

# apply LINE REFERENCE: LINE goes into the file, the answer's commands run, TierPlan is restarted once
# and runs REFERENCE.
apply() {
  local since starts was
  was="$(server_id)"
  since="$(eng date +%s)"
  write_image_line "$1" || { bad "the line could not be put into the file"; return 1; }
  check "the answer's commands run as they are written, with \"$1\"" run_the_steps
  check "TierPlan runs what the file names" runs_reference "$2"
  starts="$(starts_since "${since}")"
  check "TierPlan was restarted once (${starts} starts)" test "${starts}" = 1
  check "it is another start than before" test "$(server_id)" != "${was}"
  check "About says that the file matches" file_says matches "$3"
  check "the bell has no entry of a file" bell_has_no_file
  check "there is one TierPlan and no helper" one_tierplan
  check "it is ${GOOD_VERSION}" is_version "${GOOD_VERSION}"
  witnesses
}

once_more_changes_nothing() {
  local was since starts
  was="$(server_id)"
  since="$(eng date +%s)"
  run_the_steps || return 1
  holds_no_more || return 1
  starts="$(starts_since "${since}")"
  [ "$(server_id)" = "${was}" ] && [ "${starts}" = 0 ] && return 0
  echo "  ${starts} starts, TierPlan is $(server_id | cut -c1-12), was $(cut -c1-12 <<<"${was}")"
  return 1
}

part_file_corrected() {
  local proposed exact was other
  if [ "${SHAPE}" = compose ]; then
    was="$(server_id)"
    other="$(ndocker "${M1}" inspect -f '{{.Id}} {{.State.StartedAt}}' "${PROJECT}-other-1")"
    check "docker compose up -d with the unchanged file runs" node_sh "cd '${COMPOSE_DIR}' && docker compose up -d >/dev/null 2>&1"
    check "it leaves TierPlan's container alone" test "$(server_id)" = "${was}"
    check "it leaves the other service alone" test "$(ndocker "${M1}" inspect -f '{{.Id}} {{.State.StartedAt}}' "${PROJECT}-other-1")" = "${other}"
  fi
  check "About says that the file names ${OLD_VERSION#v}, older than what runs" file_says older "${OLD_VERSION#v}"
  cp "${WORK}/install.json" "${WORK}/answer.json"
  proposed="$(jq -r .fileImage.proposedLine "${WORK}/answer.json")"
  exact="$(jq -r .fileImage.exactLine "${WORK}/answer.json")"
  echo "NOTE: ${SCENARIO}: proposed \"${proposed}\", exact \"${exact}\""
  check "the proposed line names the running minor" test "${proposed}" = "image: ${REPOSITORY}:${LINE_TAG}"
  check "the exact line names the running version with its digest" test "${exact}" = "image: ${REPOSITORY}:${GOOD_VERSION#v}@${DIGEST[${GOOD_VERSION#v}]}"
  check "the bell warns the admin of the file" bell_warns_of_the_file
  check "a user without rights sees nothing of the file" viewer_sees_nothing
  check "an older TierPlan on the newer database says that the file is probably it" older_says_it_is_the_file
  check "nothing of this changed the file" file_unchanged "${SUM_BEFORE}"

  apply "${proposed}" "${REPOSITORY}:${LINE_TAG}" "${LINE_TAG}" || return 1
  if [ "${SHAPE}" = compose ]; then
    # The other line of the same answer, with its digest.
    apply "${exact}" "${REPOSITORY}:${GOOD_VERSION#v}@${DIGEST[${GOOD_VERSION#v}]}" "${GOOD_VERSION#v}" || return 1
  fi
  check "the same commands once more change nothing" once_more_changes_nothing
  check "a change is accepted" changes_work_again "${SHAPE}-file"
}

# ---- the way back by hand, from the page ----

# guide_blocks HEADING FOLDER writes each sh block of the part of docs/upgrade.md under HEADING to
# FOLDER/1, FOLDER/2 and so on, without the indentation of a list.
guide_blocks() {
  rm -rf "$2"
  mkdir -p "$2"
  awk -v heading="$1" -v dir="$2" '
    $0 == heading { inside = 1; next }
    !inside { next }
    !block && /^##+ / { exit }
    !block && /^ *```sh$/ { block = 1; match($0, /^ */); indent = RLENGTH; n++; next }
    block && /^ *```$/ { block = 0; next }
    block { print substr($0, indent + 1) >(dir "/" n) }
  ' docs/upgrade.md
}

guide_count() { find "$1" -type f | wc -l; }

# One shell on the node, in which the blocks are run one after another, as the page says.
GUIDE_OUT=""
GUIDE_RC=0
guide_open() {
  # shellcheck disable=SC2016
  coproc GUIDE { "${DOCKER}" exec -i "${ENGINE}" sh -c 'cd "$1" && exec sh 2>&1' sh "${ON_NODE}"; }
}

guide_close() {
  local pid="${GUIDE_PID:-}" in="${GUIDE[1]:-}"
  [ -n "${pid}" ] || return 0
  exec {in}>&-
  wait "${pid}" 2>/dev/null || true
}

# guide TEXT runs TEXT in that shell. Its output is in GUIDE_OUT and its exit status in GUIDE_RC.
guide() {
  local line
  GUIDE_OUT=""
  GUIDE_RC=1
  printf '{\n%s\n} </dev/null\nrc=$?; printf "\\n__end__ %%s\\n" "$rc"\n' "$1" >&"${GUIDE[1]}" || return 1
  while IFS= read -r -t 600 line <&"${GUIDE[0]}"; do
    if [[ "${line}" == "__end__ "* ]]; then
      GUIDE_RC="${line#* }"
      return 0
    fi
    GUIDE_OUT+="${line}"$'\n'
  done
  return 1
}

# step NAME TEXT [WANTED]: the block runs, and its output holds WANTED. Where it does not, the output is
# shown without the lines that speak of a token.
step() {
  local shown
  if guide "$2" && { [ "$#" -lt 3 ] || [[ "${GUIDE_OUT}" == *"$3"* ]]; }; then
    pass "guide: $1"
    return 0
  fi
  shown="$(redact <<<"${GUIDE_OUT}" | grep -v '^$' | tail -n 4 | cut -c1-250 | tr '\n' ' ')"
  bad "guide: $1" "exit ${GUIDE_RC}: ${shown}"
  return 1
}

# silent NAME TEXT: the block prints nothing, as the page says it must.
silent() {
  if guide "$2" && [ -z "$(tr -d '[:space:]' <<<"${GUIDE_OUT}")" ]; then
    pass "guide: $1"
    return 0
  fi
  bad "guide: $1" "it printed $(redact <<<"${GUIDE_OUT}" | grep -v '^$' | head -n 3 | tr '\n' ' ')"
  return 1
}

plan_of() { eng cat "${FOLDER}/plan.json" | jq -r "$1"; }

# begin_stuck VERSION starts an update to the release that fails, and leaves it to be stopped.
begin_stuck() {
  offered "$1" && downloads "$1" && all_checks_pass || return 1
  take_before || return 1
  # The tasks of before: swarm keeps the failed one of the update that was rolled back.
  if is_service; then
    node_sh "docker service ps -q --no-trunc '${SERVICE}' >'${ON_NODE}/tasks.before'" || return 1
  fi
  post_start || return 1
  HELPER="tierplan-update-helper-${UPDATE_ID}"
}

# wait_on_node TEXT waits on the node, up to two minutes, for TEXT to succeed.
wait_on_node() {
  node_sh "i=0; until $1; do i=\$((i+1)); [ \$i -lt 1200 ] || exit 1; sleep 0.1; done"
}

# lose_the_helper_of_a_service: the helper is paused after the switch, the new version fails, the
# service is brought to no replica and the helper is gone. TierPlan cannot leave this by itself.
lose_the_helper_of_a_service() {
  wait_on_node "docker service inspect --format '{{.Spec.TaskTemplate.ContainerSpec.Image}}' '${SERVICE}' | grep -qF ':${BAD_VERSION#v}@' && docker pause '${HELPER}' >/dev/null 2>&1" \
    || { echo "  the service was not switched"; return 1; }
  wait_on_node "docker service ps --no-trunc --format '{{.ID}} {{.Image}} {{.CurrentState}}' '${SERVICE}' | grep -vF -f '${ON_NODE}/tasks.before' | grep -F ':${BAD_VERSION#v}@' | grep -q ' Failed '" \
    || { echo "  no task of the new version failed"; return 1; }
  ndocker "${M1}" service scale "${SERVICE}=0" >/dev/null || return 1
  ndocker "${M1}" rm -f "${HELPER}" >/dev/null
}

# lose_the_helper_of_compose: the helper is paused once the new container runs beside the renamed old
# one, the new version fails and is started again by its restart policy, somebody stops it and the
# helper is gone. With the new version left to restart, it would make a new helper itself.
lose_the_helper_of_compose() {
  local name="${PREFIX}compose"
  wait_on_node "docker inspect --format '{{.State.Running}} {{.Config.Image}}' '${name}' 2>/dev/null | grep -q '^true .*:${BAD_VERSION#v}@' && docker pause '${HELPER}' >/dev/null 2>&1" \
    || { echo "  the new container did not run"; return 1; }
  wait_on_node "[ \"\$(docker inspect --format '{{.RestartCount}}' '${name}')\" -gt 0 ]" \
    || { echo "  the new version did not end"; return 1; }
  ndocker "${M1}" stop "${name}" >/dev/null || return 1
  ndocker "${M1}" rm -f "${HELPER}" >/dev/null
}

# stuck: there is no result of this update, no helper, no TierPlan that runs, and the data is the new
# version's.
stuck() {
  local running helpers now
  running="$(ndocker "${M1}" ps -q --filter "volume=${VOLUME}" | grep -c . || true)"
  helpers="$(ndocker "${M1}" ps -aq --filter label=tierplan.role=update-helper | grep -c . || true)"
  now="$(database)" || return 1
  ! has_result && [ "${running}" = 0 ] && [ "${helpers}" = 0 ] && [ "${now%% *}" = "${FAULT_SCHEMA}" ] && return 0
  echo "  result: $(has_result && echo yes || echo no), ${running} containers run, ${helpers} helpers, database ${now}"
  return 1
}

# last_says_not_done: Last update records the update as not done.
last_says_not_done() {
  api GET /api/settings/self-update
  [ "${CODE}" = 200 ] && jq -e --arg u "${UPDATE_ID}" --arg t "${BAD_VERSION}" \
    '.inProgress == null and .last.updateId == $u and .last.outcome == "failed" and .last.to == $t' "${WORK}/api.out" >/dev/null && {
    echo "NOTE: ${SCENARIO}: Last update says $(answer '.last | {outcome, reason, by, step, dataRestored} | tojson')"
    return 0
  }
  echo "  status ${CODE}, $(answer '{inProgress, last} | tojson' | cut -c1-400)"
  return 1
}

# signs_in_again: the old server answers, and the admin signs in to it.
signs_in_again() { server_up && sign_in; }

# after_by_hand: what holds once the page's last block has run.
after_by_hand() {
  local _
  for _ in $(seq 1 120); do
    NAME="$(server_name)"
    [ -z "${NAME}" ] || break
    sleep 1
  done
  check "the old version runs and the admin signs in" signs_in_again
  check "it is ${GOOD_VERSION}" is_version "${GOOD_VERSION}"
  check "TierPlan holds no change" holds_no_more
  check "there is one TierPlan and no helper" one_tierplan
  check "the database has nothing of the failed version's migration" the_data_is_the_old_one
  check "the stack of just before the update is there" has_stack just-before-hand
  check "the witness environment is there and online" env_online
  check "the stack from the start is there" has_stack kept-stack
  check "the job from before is there" has_job
  check "Last update records the update as not done" last_says_not_done
  check "the snapshot is still in backups" the_snapshot_is_there "${GOOD_VERSION}"
  ! has_file || check "the file has the same hash as before" file_unchanged "${SUM_BEFORE}"
  check "a change is accepted" changes_work_again "${SHAPE}-hand"
}

# The way back of a swarm service, hand-made or of a stack: "Look on a swarm" and "Go back by hand on a
# swarm" of docs/upgrade.md.
part_back_by_hand_swarm() {
  local look="${WORK}/look" back="${WORK}/back" data id snapshot image settings n action order b
  guide_blocks '### Look on a swarm' "${look}"
  guide_blocks '### Go back by hand on a swarm' "${back}"
  check "the page's two parts have the blocks that are run here" test "$(guide_count "${look}") $(guide_count "${back}")" = "6 11"
  releases "${OLD_VERSION}" "${GOOD_VERSION}" "${BAD_VERSION}" || return 1
  check "a stack is made just before the start" make_stack just-before-hand
  begin_stuck "${BAD_VERSION}" || { bad "the update could not be started"; return 1; }
  check "the helper is lost after the new version failed, with no replica left" lose_the_helper_of_a_service || return 1
  check "TierPlan cannot leave this by itself" stuck
  id="${UPDATE_ID}"

  guide_open
  b="$(<"${look}/1")"
  step "name the service" "${b//SERVICE=tierplan_tierplan/SERVICE=${SERVICE}}"
  step "look at the tasks, the containers, the image and the mounts" "$(<"${look}/2")" "/data" || return 1
  # The source stands on the line below the one of the target /data.
  data="$(awk 'found { print; exit } / at \/data, from:$/ { found = 1 }' <<<"${GUIDE_OUT}")"
  b="$(<"${look}/3")"
  step "put the data's source into the shell" "${b//PASTE-THE-SOURCE/${data}}"
  step "read what the update wrote" "$(<"${look}/4")" '"updateId"' || return 1
  snapshot="$(plan_of .snapshot)"
  snapshot="${snapshot##*/}"
  image="$(plan_of .server.service.image)"
  [[ "${image}" == *@sha256:* ]] || image="$(plan_of .from.imageId)"
  settings="$(plan_of '.server.service.updateSettings // empty | "\(.parallelism) \(.failureAction) \(.order)"')"
  read -r n action order <<<"${settings}"
  check "the listing names the update and the snapshot" test "${GUIDE_OUT}" != "${GUIDE_OUT//${id}/}" -a "${GUIDE_OUT}" != "${GUIDE_OUT//${snapshot}/}"
  check "the listing says that there is no result" test "${GUIDE_OUT}" != "${GUIDE_OUT//no result/}"
  b="$(<"${look}/5")"
  step "put the ID into the shell" "${b//PASTE-THE-ID/${id}}"

  step "1: stop and remove the helper" "$(<"${back}/1")"
  step "2: take the replica away" "$(<"${back}/2")"
  silent "3: nothing of the update runs" "$(<"${back}/3")" || { guide_close; return 1; }
  step "4: the snapshot is in backups" "$(<"${back}/4")" "${snapshot}"
  b="$(<"${back}/5")"
  step "4: put the database back" "${b//SNAPSHOT/${snapshot}}" "the database is back" || { guide_close; return 1; }
  step "5: set the update aside" "$(<"${back}/6")"
  b="$(<"${back}/7")"
  step "6: choose the old image" "${b//PASTE-THE-IMAGE/${image}}"
  step "7: start it with one replica" "$(<"${back}/8")"
  step "8: look that it runs" "$(<"${back}/10")" "Running"
  if [ "${SHAPE}" = swarm_service ]; then
    b="$(<"${back}/11")"
    b="${b// N / ${n} }"
    b="${b//ACTION/${action}}"
    b="${b//ORDER/${order}}"
    check "plan.json has the three update settings" test -n "${n}" -a -n "${action}" -a -n "${order}"
    step "put the service's update settings back" "${b}"
  fi
  guide_close
  if [ "${SHAPE}" = swarm_stack ]; then
    check "a stack deploy of the corrected file runs" node_sh "docker stack deploy -c '${STACK_FILE_ON_NODE}' '${STACK}' >/dev/null 2>&1"
    # The deploy resolves the file's floating tag: the same image, under another name.
    check "TierPlan runs what the file names" runs_reference "${REPOSITORY}:${LINE_TAG}"
  fi

  after_by_hand
  if [ "${SHAPE}" = swarm_service ]; then
    check "the service's spec is the one from before" test "$(spec_of "${SERVICE}")" = "${SPEC_BEFORE}"
  else
    check "the settings are those from before" settings_as_before
    check "the update settings are the stack file's again" test "$(spec_of "${SERVICE}" | jq -c .UpdateConfig)" = "$(jq -c .UpdateConfig <<<"${SPEC_BEFORE}")"
  fi
}

# The way back of a compose project: "Look" and "Go back by hand" of docs/upgrade.md.
part_back_by_hand_compose() {
  local look="${WORK}/look" back="${WORK}/back" name="${PREFIX}compose" id snapshot policy was b
  guide_blocks '### Look' "${look}"
  guide_blocks '### Go back by hand' "${back}"
  check "the page's two parts have the blocks that are run here" test "$(guide_count "${look}") $(guide_count "${back}")" = "4 8"
  releases "${OLD_VERSION}" "${GOOD_VERSION}" "${BAD_VERSION}" || return 1
  check "a stack is made just before the start" make_stack just-before-hand
  begin_stuck "${BAD_VERSION}" || { bad "the update could not be started"; return 1; }
  was="${OLD_CONTAINER}"
  check "the helper is lost after the rename, when the new version has failed" lose_the_helper_of_compose || return 1
  check "TierPlan cannot leave this by itself" stuck
  id="${UPDATE_ID}"

  guide_open
  step "look at the containers" "$(<"${look}/1")" "${name}-${id}"
  b="$(<"${look}/2")"
  b="${b//NAME=tierplan/NAME=${name}}"
  step "name the old container" "${b//PASTE-THE-ID/${id}}" "${name}-${id}" || { guide_close; return 1; }
  step "read what the update wrote" "$(<"${look}/3")" '"updateId"' || { guide_close; return 1; }
  snapshot="$(plan_of .snapshot)"
  snapshot="${snapshot##*/}"
  policy="$(plan_of .server.restartPolicy.name)"
  check "the listing names the update and the snapshot" test "${GUIDE_OUT}" != "${GUIDE_OUT//${id}/}" -a "${GUIDE_OUT}" != "${GUIDE_OUT//${snapshot}/}"
  check "the listing says that there is no result" test "${GUIDE_OUT}" != "${GUIDE_OUT//no result/}"
  step "the image of the old TierPlan" "$(<"${look}/4")" "sha256:"

  step "1: stop every TierPlan of the update" "$(<"${back}/1")"
  silent "2: none of them runs" "$(<"${back}/2")" || { guide_close; return 1; }
  step "3: the snapshot is in backups" "$(<"${back}/3")" "${snapshot}"
  b="$(<"${back}/4")"
  step "3: put the database back" "${b//SNAPSHOT/${snapshot}}" "the database is back" || { guide_close; return 1; }
  step "4: keep the new version's log and remove its container" "$(<"${back}/5")"
  step "5: give the old container its name back" "$(<"${back}/6")"
  b="$(<"${back}/7")"
  step "6: give it its restart policy back" "${b//POLICY/${policy}}"
  step "7: set the update aside and start TierPlan" "$(<"${back}/8")"
  guide_close

  after_by_hand
  check "it is the old container" test "$(inspect "${name}" | jq -r .Id)" = "${was}"
  check "the settings are those from before" settings_as_before
  check "docker compose lists it" node_sh "cd '${COMPOSE_DIR}' && docker compose ps --format '{{.Name}} {{.State}}' | grep -qx '${name} running'"
  local before
  before="$(server_id)"
  check "docker compose up -d runs" node_sh "cd '${COMPOSE_DIR}' && docker compose up -d >/dev/null 2>&1"
  check "it leaves TierPlan's container alone" test "$(server_id)" = "${before}"
}

part_back_by_hand() {
  if [ "${SHAPE}" = compose ]; then
    part_back_by_hand_compose
  else
    part_back_by_hand_swarm
  fi
}

# ---- one shape ----

# explain prints what there is to see of a failed part: names and states, no log.
explain() {
  echo "--- the containers of ${M1} (name, image, state)"
  ndocker "${M1}" ps -a --filter "name=${PREFIX}" --format '{{.Names}} {{.Image}} {{.State}}: {{.Status}}' | cut -c1-200 || true
  if is_service; then
    ndocker "${M1}" service ps --no-trunc --format '{{.Image}} {{.CurrentState}} {{.Error}}' "${SERVICE}" | cut -c1-200 || true
  fi
  echo "--- the update's result and step"
  jq -c '{outcome, by, step, reason}' <<<"${RESULT:-null}" || true
  { eng cat "${FOLDER}/journal.json" | jq -c '{step, reason}'; } 2>/dev/null || true
  if [ -n "${SELF_UPDATE_LOG_DIR:-}" ]; then
    local dir="${SELF_UPDATE_LOG_DIR}/${SHAPE}-${PART// /-}" container
    mkdir -p "${dir}"
    redact <"${WORK}/helper.log" >"${dir}/helper.log" || true
    container="$(server_name || true)"
    [ -z "${container}" ] || edocker logs "${container}" 2>&1 | redact >"${dir}/server.log" || true
    eng cat "${FOLDER}/failed.log" 2>/dev/null | redact >"${dir}/failed.log" || true
    echo "--- logs kept in ${dir}"
  fi
}

PART=""
# part NAME FUNCTION runs a part of the shape and prints its line only when every check was made and
# passed. It returns 1 when the shape cannot go on.
part() {
  local before="${SCENARIO_FAILURES}" rc=0 began="${SECONDS}"
  PART="$1"
  echo "--- ${SHAPE}: ${PART}"
  "$2" || rc=1
  guide_close
  echo "NOTE: ${SCENARIO}: ${PART} took $((SECONDS - began)) s"
  if [ "${rc}" = 0 ] && [ "${SCENARIO_FAILURES}" = "${before}" ]; then
    echo "PASS shape ${SHAPE}: ${PART}"
    return 0
  fi
  [ "${SCENARIO_FAILURES}" != "${before}" ] || bad "${PART} did not reach its end"
  explain
  return "${rc}"
}

install_shape() {
  releases "${OLD_VERSION}" "${GOOD_VERSION}" || { bad "the file of releases could not be written"; return 1; }
  "install_${SHAPE}" || { bad "TierPlan ${OLD_VERSION} could not be installed"; return 1; }
  local _
  for _ in $(seq 1 120); do
    NAME="$(server_name)"
    [ -z "${NAME}" ] || break
    sleep 1
  done
  server_up || { bad "TierPlan ${OLD_VERSION} did not answer within 120 seconds"; return 1; }
  set_up "${NAME}" || { bad "the first admin could not be made"; return 1; }
  witness_rows || { bad "the witnesses could not be made" "${ROWS_FAILED}"; return 1; }
  start_again || { bad "TierPlan did not answer after it was started again"; return 1; }
  env_online || { bad "the witness environment did not come online again"; return 1; }
  MOUNT="$(edocker volume inspect -f '{{.Mountpoint}}' "${VOLUME}")" || { bad "the data volume cannot be found"; return 1; }
  FOLDER="${MOUNT}/selfupdate"
  check "it is ${OLD_VERSION}" is_version "${OLD_VERSION}"
  check "TierPlan says that it can be updated in one click" capable yes
  check "TierPlan names its shape" test "$(answer .shape)" = "${SHAPE}"
}

one_shape() {
  SHAPE="$1"
  SCENARIO="$1"
  SCENARIO_FAILURES=0
  SERVICE=""
  RESULT=""
  : >"${WORK}/helper.log"
  echo "=== ${SHAPE}"
  local began="${SECONDS}"
  if install_shape; then
    if part updated part_updated \
      && { ! has_file || part "file corrected" part_file_corrected; } \
      && part "rolled back" part_rolled_back; then
      [ "${SHAPE}" = docker_run ] || part "back by hand" part_back_by_hand || true
    fi
  else
    PART=install
    explain
  fi
  remove_install || bad "the install could not be removed"
  echo "NOTE: ${SHAPE} took $((SECONDS - began)) s"
  SCENARIO=""
}

# ---- the run ----

started="${SECONDS}"
NODE_PREPARED=yes
REGISTRY_ID=""
# What a stopped run left behind, with the label, goes first.
remove_all
OTHERS_BEFORE="$(others)"
picture "${WORK}/swarm.before"

if prepare_node; then
  if witness_up; then
    for shape in ${SHAPES}; do
      one_shape "${shape}"
    done
  else
    bad "the witness engine could not be started"
  fi
else
  bad "the node could not be prepared"
fi

# ---- nothing is left, and nothing else changed ----

remove_all
NODE_PREPARED=""
picture "${WORK}/swarm.after"
if cmp -s "${WORK}/swarm.before" "${WORK}/swarm.after"; then
  pass "the dev swarm is as before the run: containers, images, volumes, networks, services, nodes, hosts file and certificates"
else
  bad "the dev swarm is as before the run" "$(diff "${WORK}/swarm.before" "${WORK}/swarm.after" | grep '^[<>]' | head -n 8 | cut -c1-160 | tr '\n' ' ')"
fi
if [ "$(others)" = "${OTHERS_BEFORE}" ]; then
  pass "the other services are unchanged: $(awk 'NF == 4 {printf "%s %s, ", $1, $3}' <<<"${OTHERS_BEFORE}" | sed 's/, $//')"
else
  bad "the other services are unchanged"
fi
left="$("${DOCKER}" ps -aq --filter "name=${PREFIX}" | tr '\n' ' ')"
check "no container of the script's is left on this machine" test -z "${left}"
echo "NOTE: the run took $((SECONDS - started)) s for: ${SHAPES}"

exec >&3 2>&1
wait "${TEE}" || true
if grep -qF -f <(sed '/^$/d;/^null$/d' "${WORK}/canaries") "${WORK}/output"; then
  bad "no password or token is in the output"
else
  pass "no password or token is in the output"
fi

if [ "${FAILURES}" -gt 0 ]; then
  echo "SELF-UPDATE SHAPES FAIL"
  exit 1
fi
echo "SELF-UPDATE SHAPES PASS"
