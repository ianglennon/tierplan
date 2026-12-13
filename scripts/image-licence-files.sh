#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# SPDX-FileCopyrightText: 2026 The TierPlan Authors
#
# Usage: scripts/image-licence-files.sh IMAGE LABEL
#
# Checks what every TierPlan image must carry of TierPlan's own licence:
#
#   - the label org.opencontainers.image.licenses equals LABEL exactly (case-sensitive);
#   - /licenses/tierplan/ holds LICENSE and NOTICE and nothing else, both non-empty;
#   - LICENSE is the Apache License 2.0 text (sha256 pinned below) and NOTICE is
#     byte-identical to the NOTICE in this repository.
#
# The files are read from the archive `docker cp` makes of a container that was created
# and never started (a distroless image has no shell). Needs Docker and tar. Removes what
# it creates; the container carries the label tierplan.ci.owner (TIERPLAN_CI_OWNER,
# local-<pid> when unset) so `make ci-clean` removes what a cancelled CI job left.
# Prints "IMAGE LICENCE FILES FAIL: <reason>" on stderr and exits 1 on any miss.
set -euo pipefail

cd "$(dirname "$0")/.."

[ "$#" -eq 2 ] || { echo "usage: scripts/image-licence-files.sh IMAGE LABEL" >&2; exit 2; }
IMAGE="$1"
WANT_LABEL="$2"

# The Apache License 2.0 as apache.org serves it (202 lines, 11,358 bytes).
APACHE_LICENSE_SHA256="cfc7749b96f63bd31c3c42b5c471bf756814053e847c10f3eb003417bc523d30"

NAME="tierplan-licence-files-$$"
OWNER_LABEL="tierplan.ci.owner=${TIERPLAN_CI_OWNER:-local-$$}"
WORK="$(mktemp -d)"

cleanup() {
  docker rm -fv "${NAME}" >/dev/null 2>&1 || true
  rm -rf "${WORK}"
}
trap cleanup EXIT

fail() {
  echo "IMAGE LICENCE FILES FAIL: $1" >&2
  exit 1
}

pass() { echo "PASS: $1"; }

docker image inspect "${IMAGE}" >/dev/null 2>&1 \
  || fail "${IMAGE} not found"

# 1. The label, by exact string equality.
got_label="$(docker image inspect -f '{{index .Config.Labels "org.opencontainers.image.licenses"}}' "${IMAGE}")" \
  || fail "could not read the labels of ${IMAGE}"
[ "${got_label}" = "${WANT_LABEL}" ] \
  || fail "${IMAGE} label org.opencontainers.image.licenses is '${got_label}', want '${WANT_LABEL}'"
pass "${IMAGE} label org.opencontainers.image.licenses is ${WANT_LABEL}"

# 2. The directory listing: exactly tierplan/, tierplan/LICENSE and tierplan/NOTICE.
docker create --label "${OWNER_LABEL}" --name "${NAME}" "${IMAGE}" >/dev/null \
  || fail "could not create a container from ${IMAGE}"
docker cp "${NAME}:/licenses/tierplan" - >"${WORK}/tierplan.tar" 2>"${WORK}/cp.err" \
  || fail "${IMAGE} has no /licenses/tierplan/ ($(tr '\n' ' ' <"${WORK}/cp.err"))"
tar -tf "${WORK}/tierplan.tar" | sort >"${WORK}/names" \
  || fail "could not list /licenses/tierplan/ of ${IMAGE}"
printf 'tierplan/\ntierplan/LICENSE\ntierplan/NOTICE\n' >"${WORK}/want"
cmp -s "${WORK}/names" "${WORK}/want" \
  || fail "/licenses/tierplan/ of ${IMAGE} must hold exactly LICENSE and NOTICE, it holds: $(tr '\n' ' ' <"${WORK}/names")"

# 3. Both files non-empty, LICENSE the pinned text, NOTICE this repository's.
mkdir "${WORK}/x"
tar -xf "${WORK}/tierplan.tar" -C "${WORK}/x" \
  || fail "could not unpack /licenses/tierplan/ of ${IMAGE}"
[ -s "${WORK}/x/tierplan/LICENSE" ] || fail "/licenses/tierplan/LICENSE of ${IMAGE} is empty"
[ -s "${WORK}/x/tierplan/NOTICE" ] || fail "/licenses/tierplan/NOTICE of ${IMAGE} is empty"
got_sha="$(sha256sum "${WORK}/x/tierplan/LICENSE" | cut -d' ' -f1)"
[ "${got_sha}" = "${APACHE_LICENSE_SHA256}" ] \
  || fail "/licenses/tierplan/LICENSE of ${IMAGE} has sha256 ${got_sha}, want the Apache-2.0 text ${APACHE_LICENSE_SHA256}"
cmp -s "${WORK}/x/tierplan/NOTICE" NOTICE \
  || fail "/licenses/tierplan/NOTICE of ${IMAGE} differs from the NOTICE in this repository"
pass "${IMAGE} carries /licenses/tierplan/LICENSE (Apache-2.0 text) and NOTICE (this repository's)"
