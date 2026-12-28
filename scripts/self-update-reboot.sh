#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# SPDX-FileCopyrightText: 2026 The TierPlan Authors
#
# TierPlan's update of itself on a machine that loses its power in the middle of it (SELF-05, SELF-08;
# D-22, D-47, D-51). The machine is a small virtual one: Debian 13 with Docker Engine 29 from Docker's
# own packages, started by QEMU in a container that this script makes and removes. Nothing is
# installed on the host. The old server, the plan and the checks are those of
# scripts/self-update-smoke.sh.
#
# TIERPLAN_REBOOT_AT names the stages, by default all eight:
#   stopped renamed created started    the helper of a good update waits after that step
#   soak                               the new server is ready and is watched; nothing waits
#   new_removed db_restored old_started  the helper of a failing update waits after that step
# At the stage the power is cut and comes back, once per stage.
#
# The power cut: QEMU and the server of its disk are killed with SIGKILL, and started again on the
# same disk. The disk is served by nbdkit with a write-back cache of its own: what the machine wrote
# reaches the disk's file only when the machine flushes, and the kill loses the rest, all of it, as a
# disk with a volatile cache does. So a file that was written and not flushed is gone. A part of the
# unflushed writes, or writes out of order, is not simulated. The first checks prove on the machine
# itself that a flushed file stays and an unflushed one is lost.
#
# The machine has a user-mode network with restrict=on: it reaches nothing outside itself, neither the
# LAN nor the internet, and only two forwarded ports lead into it, on the loopback address of the
# host. Its image (checked against the published SHA512SUMS), Docker's packages and TierPlan's images
# are handed in as files. The container that runs QEMU fetches the first two from Debian and Docker.
#
# After each cut: one TierPlan and no helper, in one of the two good states (a failing update only in
# the old one), with its settings, its data and its rows, and a journal that names the new boot. Only
# when every check of a stage passed the script prints "PASS reboot STAGE". The last line is
# "SELF-UPDATE REBOOT PASS", else "SELF-UPDATE REBOOT FAIL" and exit 1. No password, setup token or
# variable's value is printed.
#
# Run it with `make self-update-reboot`, or by itself, which does the same. It is no part of CI. It
# needs /dev/kvm, Docker with buildx, curl, jq, openssl, python3 and ssh, about 2.5 GB of memory and
# 10 GB of disk.
#
# Environment: TIERPLAN_REBOOT_AT, OLD_IMAGE, NEW_IMAGE and NEW_IMAGE_SCHEMA (local tags; without
# OLD_IMAGE the script calls make, which builds them), SELF_UPDATE_REBOOT_DIR (where the machine's
# files are while it runs, default .devdata), SELF_UPDATE_REBOOT_CACHE (when set, the downloads are
# kept there and used again), SELF_UPDATE_LOG_DIR (when set, the logs of a failed stage are kept
# there), TIERPLAN_CI_OWNER (the container's label), SELF_UPDATE_DOCKER and SELF_UPDATE_KVM (for the
# script's tests).
set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/.."
SELF_UPDATE_LIB=yes
# shellcheck source=scripts/self-update-smoke.sh
. scripts/self-update-smoke.sh

KVM="${SELF_UPDATE_KVM:-/dev/kvm}"
KNOWN_STAGES="stopped renamed created started soak new_removed db_restored old_started"
STAGES="${TIERPLAN_REBOOT_AT:-${KNOWN_STAGES}}"
IMAGE_VARIABLES=(OLD_IMAGE NEW_IMAGE NEW_IMAGE_SCHEMA)
VM_IMAGE=debian:13-slim
CLOUD=https://cloud.debian.org/images/cloud/trixie/latest
CLOUD_IMAGE=debian-13-genericcloud-amd64.qcow2

refuse() {
  echo "FAIL: $*"
  echo "SELF-UPDATE REBOOT FAIL"
  exit 1
}

# ---- what was asked for ----

for stage in ${STAGES}; do
  [[ " ${KNOWN_STAGES} " == *" ${stage} "* ]] || refuse "there is no stage \"${stage}\"; TIERPLAN_REBOOT_AT takes ${KNOWN_STAGES}"
done
[ -n "${STAGES// /}" ] || refuse "no stage was asked for"
[ -e "${KVM}" ] || refuse "there is no ${KVM}, so no virtual machine can run here and no reboot was tried"
for tool in "${DOCKER}" curl jq openssl python3 ssh ssh-keygen; do
  command -v "${tool}" >/dev/null || refuse "${tool} is required"
done
# By itself the script has no images; make builds them and calls it again.
[ -n "${OLD_IMAGE:-}" ] || exec make --no-print-directory self-update-reboot
for variable in "${IMAGE_VARIABLES[@]}"; do
  [ -n "${!variable:-}" ] || refuse "set ${variable}; run make self-update-reboot"
  "${DOCKER}" image inspect "${!variable}" >/dev/null 2>&1 || refuse "the image ${!variable} is not built; run make self-update-reboot"
done

# ---- clean-up ----

umask 077
mkdir -p "${SELF_UPDATE_REBOOT_DIR:-.devdata}"
WORK="$(mktemp -d "$(realpath "${SELF_UPDATE_REBOOT_DIR:-.devdata}")/self-update-reboot.XXXXXX")"

cleanup() {
  disconnect
  # The container's root made these files.
  [ -z "${ENGINE}" ] || "${DOCKER}" exec "${ENGINE}" find /vm -mindepth 1 -delete >/dev/null 2>&1 || true
  engine_remove
  rm -rf "${WORK}"
}
trap cleanup EXIT
trap 'exit 130' INT TERM HUP

ADMIN_PW="$(openssl rand -hex 16)"
VALUE="value-$(openssl rand -hex 12)"

# ---- the machine ----

SSH_PORT=""
SSH=(ssh -F /dev/null -i "${WORK}/key" -o LogLevel=ERROR -o BatchMode=yes -o IdentitiesOnly=yes
  -o UserKnownHostsFile="${WORK}/known-hosts" -o HostKeyAlias=vm -o StrictHostKeyChecking=yes
  -o ConnectTimeout=5 -o ServerAliveInterval=5 -o ServerAliveCountMax=3)

# vm COMMAND... runs a command in the machine, as root.
vm() {
  "${SSH[@]}" -p "${SSH_PORT}" -o ControlPath="${WORK}/ctl" root@127.0.0.1 "$(printf '%q ' "$@")"
}

# The engine of scripts/self-update-lib.sh is the machine here. "docker exec" leads to QEMU's container only.
eng() { vm "$@" </dev/null; }
eng_in() { vm "$@"; }
read_port() {
  PORT="$("${DOCKER}" port "${ENGINE}" 7480/tcp | sed -n '1s/.*://p')"
  SSH_PORT="$("${DOCKER}" port "${ENGINE}" 22/tcp | sed -n '1s/.*://p')"
}
follow_log() {
  "${SSH[@]}" -p "${SSH_PORT}" root@127.0.0.1 "docker logs -f $1" >>"$2" 2>&1 </dev/null &
  FOLLOWER=$!
}

# connect opens the one connection that every call uses, and disconnect ends it.
connect() {
  local _
  for _ in $(seq 1 180); do
    if "${SSH[@]}" -p "${SSH_PORT}" -o ControlPath="${WORK}/ctl" -M -N -f root@127.0.0.1 >/dev/null 2>&1 </dev/null; then
      return 0
    fi
    sleep 1
  done
  return 1
}
disconnect() {
  stop_follower
  [ -z "${SSH_PORT}" ] || ssh -F /dev/null -o ControlPath="${WORK}/ctl" -O exit root@127.0.0.1 >/dev/null 2>&1 || true
  rm -f "${WORK}/ctl"
}

# host COMMAND... runs a command in QEMU's container.
host() { "${DOCKER}" exec "${ENGINE}" "$@"; }

power_on() {
  # The disk behind its own write-back cache: see the top. The cache is a file without a name in TMPDIR.
  host sh -c 'set -e; rm -f /run/disk.sock /run/disk.pid /run/qemu.pid
    TMPDIR=/vm nbdkit -U /run/disk.sock -P /run/disk.pid --filter=cache file /vm/disk.raw cache=writeback
    until test -s /run/disk.pid; do sleep 0.1; done
    # Without a graphics card the image restarts for ever in its boot loader.
    exec qemu-system-x86_64 -enable-kvm -cpu host -smp 2 -m 2048 -no-user-config -nodefaults -vga std -display none \
      -serial file:/vm/console.log -daemonize -pidfile /run/qemu.pid \
      -drive file=nbd:unix:/run/disk.sock,format=raw,if=virtio,cache=writeback \
      -drive file=/vm/seed.iso,format=raw,if=virtio,readonly=on \
      -netdev user,id=n0,restrict=on,hostfwd=tcp:127.0.0.1:10022-:22,hostfwd=tcp:127.0.0.1:17480-:7480 \
      -device virtio-net-pci,netdev=n0,romfile= -device virtio-rng-pci' >/dev/null || return 1
  connect
}

# power_cut ends the disk first, so that nothing is flushed on the way out.
power_cut() {
  host sh -c 'd=$(cat /run/disk.pid); q=$(cat /run/qemu.pid); kill -9 "$d" "$q"
    while kill -0 "$d" 2>/dev/null || kill -0 "$q" 2>/dev/null; do sleep 0.05; done' || return 1
  disconnect
}

# fetch gets the machine's image and Docker's packages. What is in the cache already is used again; the image is
# checked against the published checksum either way.
fetch() {
  host sh -c 'set -e; export DEBIAN_FRONTEND=noninteractive
    apt-get update -qq; apt-get install -y -qq --no-install-recommends ca-certificates curl
    curl -fsSL https://download.docker.com/linux/debian/gpg -o /etc/apt/docker.asc
    echo "deb [signed-by=/etc/apt/docker.asc] https://download.docker.com/linux/debian trixie stable" >/etc/apt/sources.list.d/docker.list
    apt-get update -qq
    mkdir -p /cache/debs
    ls /cache/debs/docker-ce_*.deb >/dev/null 2>&1 || apt-get install -y -qq --no-install-recommends --download-only \
      -o Dir::Cache::archives=/cache/debs "docker-ce=5:29.*" "docker-ce-cli=5:29.*" containerd.io
    apt-get install -y -qq --no-install-recommends qemu-system-x86 qemu-utils nbdkit xorriso socat
    curl -fsSL "$1/SHA512SUMS" | grep " $2\$" >/cache/sum
    cd /cache; test -s sum
    sha512sum -c --status sum 2>/dev/null || { curl -fsSL "$1/$2" -o "$2"; sha512sum -c --status sum; }' \
    sh "${CLOUD}" "${CLOUD_IMAGE}" >"${WORK}/fetch.log" 2>&1
}

# seed makes the disk and what the machine reads at its first start: the keys of its SSH server and of this script.
seed() {
  ssh-keygen -q -t ed25519 -N '' -C reboot-test -f "${WORK}/key" || return 1
  ssh-keygen -q -t ed25519 -N '' -C vm -f "${WORK}/host-key" || return 1
  echo "vm $(cat "${WORK}/host-key.pub")" >"${WORK}/known-hosts"
  {
    echo '#cloud-config'
    echo 'disable_root: false'
    echo 'ssh_authorized_keys:'
    echo "  - $(cat "${WORK}/key.pub")"
    echo 'users:'
    echo '  - name: root'
    echo '    ssh_authorized_keys:'
    echo "      - $(cat "${WORK}/key.pub")"
    echo 'ssh_deletekeys: true'
    echo 'ssh_genkeytypes: []'
    echo 'ssh_keys:'
    echo '  ed25519_private: |'
    sed 's/^/    /' "${WORK}/host-key"
    echo "  ed25519_public: $(cat "${WORK}/host-key.pub")"
  } >"${WORK}/vm/user-data"
  printf 'instance-id: reboot-test\nlocal-hostname: reboot-test\n' >"${WORK}/vm/meta-data"
  host sh -c 'set -e; cd /vm
    xorriso -as mkisofs -quiet -volid cidata -joliet -rock -output seed.iso user-data meta-data
    rm user-data
    qemu-img convert -O raw "/cache/$1" disk.raw; qemu-img resize -q -f raw disk.raw 10G' sh "${CLOUD_IMAGE}" >>"${WORK}/fetch.log" 2>&1
}

# install puts Docker's packages into the machine.
install_docker() {
  # Exit 2 is "done, with something to say", of the network that leads nowhere for one.
  eng cloud-init status --wait >/dev/null 2>&1 || true
  eng systemctl disable --now apt-daily.timer apt-daily-upgrade.timer >/dev/null 2>&1 || true
  eng mkdir -p /debs || return 1
  host sh -c 'cd /cache/debs && tar -cf - ./*.deb' | eng_in tar -C /debs -xf - || return 1
  eng sh -c 'DEBIAN_FRONTEND=noninteractive dpkg -i /debs/*.deb >/debs/log 2>&1 && rm -r /debs' && return 0
  eng tail -n 5 /debs/log >&2 || true
  return 1
}

reaches_nothing() {
  ! eng timeout 5 bash -c 'exec 3<>/dev/tcp/1.1.1.1/443' 2>/dev/null \
    && ! eng timeout 5 bash -c 'exec 3<>/dev/tcp/10.0.2.2/22' 2>/dev/null
}

boot_id() { eng cat /proc/sys/kernel/random/boot_id; }

# the_cut_is_one proves what a power cut does here: a flushed file stays, an unflushed one is lost.
the_cut_is_one() {
  eng sh -c 'echo kept >/root/flushed; sync; echo lost >/root/unflushed' || return 1
  power_cut && power_on || return 1
  [ "$(eng cat /root/flushed)" = kept ] || { echo "  the flushed file is lost"; return 1; }
  eng test ! -s /root/unflushed || { echo "  the file that was not flushed is still there"; return 1; }
}

machine_start() {
  local cache="${WORK}/cache"
  mkdir "${WORK}/vm"
  if [ -n "${SELF_UPDATE_REBOOT_CACHE:-}" ]; then cache="$(realpath "${SELF_UPDATE_REBOOT_CACHE}")"; else cache="${WORK}/vm/cache"; fi
  mkdir -p "${cache}"
  ENGINE="tierplan-selfupdate-$$-reboot"
  "${DOCKER}" run -d --init --name "${ENGINE}" --label "${LABEL}" --device "${KVM}:/dev/kvm" \
    -p 127.0.0.1::22 -p 127.0.0.1::7480 -v "${WORK}/vm:/vm" -v "${cache}:/cache" \
    "${VM_IMAGE}" sleep infinity >/dev/null || { bad "the container of the machine could not be started"; return 1; }
  read_port
  fetch || { bad "the machine's image or packages could not be fetched, or the checksum does not match"; tail -n 5 "${WORK}/fetch.log" >&2; return 1; }
  pass "the image of the machine has its published checksum"
  seed || { bad "the machine's disk could not be made"; return 1; }
  # The machine knows no way back to an address outside its own network. Through these relays every connection comes
  # from this container's loopback address, which QEMU turns into one of the machine's network.
  "${DOCKER}" exec -d "${ENGINE}" socat TCP-LISTEN:22,fork,reuseaddr TCP:127.0.0.1:10022
  "${DOCKER}" exec -d "${ENGINE}" socat TCP-LISTEN:7480,fork,reuseaddr TCP:127.0.0.1:17480
  power_on || { bad "the machine did not start"; return 1; }
  install_docker || { bad "Docker could not be installed in the machine"; return 1; }
  engine_wait || { bad "the machine's Docker did not answer within 90 seconds"; return 1; }
  check "the machine reaches nothing outside itself" reaches_nothing
  check "a power cut keeps what was flushed and loses what was not" the_cut_is_one
  engine_wait || { bad "Docker did not come back after the first power cut"; return 1; }
  engine_fill || return 1
  pass "machine up ($(eng uname -r), Docker $(edocker version -f '{{.Server.Version}}'), $(edocker info -f '{{.Driver}}')), images loaded"
}

# ---- a stage ----

# What is there before the helper runs has been on the disk for long, on a real machine.
before_helper() { eng sync; }

journal_boot() { eng cat "${FOLDER}/journal.json" | jq -r .bootId; }

# wait_soak waits until the helper watches a new server that is ready.
wait_soak() {
  local _
  for _ in $(seq 1 240); do
    ! has_result || return 1
    grep -q 'the new server is ready; watching it' "${WORK}/helper.log" && return 0
    sleep 1
  done
  return 1
}

boot_changed() { [ -n "$2" ] && [ "$1" != "$2" ] && [ "$2" = "$(boot_id)" ]; }

stage_body() {
  local step="$1" stop="$1" new=NEW_IMAGE good='^(updated|rolled_back)$' before outcome cut
  case "${step}" in
    soak) stop="" ;;
    # The third change of this step is the removal of the new container, after its policy and its stop.
    new_removed) stop=new_removed:3 new=NEW_IMAGE_SCHEMA good='^rolled_back$' ;;
    db_restored | old_started) new=NEW_IMAGE_SCHEMA good='^rolled_back$' ;;
  esac
  engine_reset || { bad "the machine's Docker could not be emptied"; return 1; }
  : >"${WORK}/helper.log"
  RESULT=""
  FOLDER=""
  start_old_server || { bad "TierPlan ${OLD_VERSION} could not be started"; return 1; }
  server_up || { bad "TierPlan ${OLD_VERSION} did not answer within 120 seconds"; return 1; }
  set_up "${NAME}" || { bad "the setup could not be completed"; return 1; }
  make_rows || { bad "the stack and the job could not be made" "${ROWS_FAILED}"; return 1; }
  prepare "${new}" 180 || { bad "the snapshot and the plan could not be made"; return 1; }
  start_by_script "${stop}" || { bad "the helper could not be started"; return 1; }

  if [ "${step}" = soak ]; then
    wait_soak || { bad "the new server was not watched"; return 1; }
  else
    wait_stopped "${step}" || { bad "the helper did not stop after the step ${step}"; return 1; }
  fi
  before="$(journal_boot)" || { bad "the journal cannot be read"; return 1; }
  check "before the cut the journal names this boot" test "${before}" = "$(boot_id)"
  power_cut || { bad "the power could not be cut"; return 1; }
  cut="${SECONDS}"
  power_on || { bad "the machine did not come back"; return 1; }
  engine_wait || { bad "Docker did not come back"; return 1; }
  pass "the power was cut and came back; Docker answers after $((SECONDS - cut)) seconds"
  echo "NOTE: ${step}: as Docker came back: $(edocker ps -a --format '{{.Names}} {{.State}}' | sed "s/${UPDATE_ID}/ID/g" | sort | paste -sd, -)"
  [ -z "$(edocker ps -a -q --filter "${HELPER_FILTER}")" ] || follow_helper

  wait_result 300 || { bad "there is no result.json within 300 seconds"; return 1; }
  outcome="$(jq -r .outcome <<<"${RESULT}")"
  echo "NOTE: ${step}: ${outcome}$(jq -r 'if (.reason // "") != "" then " (" + .reason + ")" else "" end' <<<"${RESULT}"), $((SECONDS - cut)) seconds after the cut"
  if ! [[ "${outcome}" =~ ${good} ]]; then
    bad "the update ended in no good state" "${outcome}"
    outcome=rolled_back
  fi
  check "the result is the helper's" result_is "${outcome}" .
  check "the journal names the new boot" boot_changed "${before}" "$(journal_boot)"
  check_end "${outcome}" "${new}"
  [ "${new}" != NEW_IMAGE_SCHEMA ] || check "the failed server had applied its migration" the_failed_server_migrated
  # Last, since it stops the server.
  check "the database has the schema from before and nothing of the fault" database_is "${SCHEMA_BEFORE}"
  scenario_complete
}

# ---- the run ----

host_lists >"${WORK}/host-before"
# The smoke's look for a slow new server, which there is none of here.
ID[NEW_IMAGE_SLOW]=none

if machine_start; then
  for stage in ${STAGES}; do
    scenario_begin 29 "reboot at ${stage}"
    stage_body "${stage}" || true
    if [ "${SCENARIO_FAILURES}" -eq 0 ] && [ -n "${SCENARIO_COMPLETE}" ]; then
      echo "PASS reboot ${stage}"
    else
      explain
    fi
  done
fi
SCENARIO=""
disconnect
"${DOCKER}" exec "${ENGINE}" find /vm -mindepth 1 -delete >/dev/null 2>&1 || true
engine_remove

ENGINE_KIND=""
host_lists >"${WORK}/host-after"
check "the host's containers, volumes and networks are as before" diff "${WORK}/host-before" "${WORK}/host-after"

if [ "${FAILURES}" -gt 0 ]; then
  echo "SELF-UPDATE REBOOT FAIL"
  exit 1
fi
echo "SELF-UPDATE REBOOT PASS"
