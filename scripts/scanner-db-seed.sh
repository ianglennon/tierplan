#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-or-later
# SPDX-FileCopyrightText: 2026 The TierPlan Authors
#
# Places a Trivy vulnerability DB into the tierplan-scanner volume of an engine by hand.
# In this release nothing distributes the DB to a host (Phase 31 does), so a dev swarm or a
# UAT host that should scan needs it put there once. `make scanner-db-seed` runs this.
#
# It writes db/trivy/trivy.db and db/trivy/metadata.json into the volume, which is where
# the scanner reads them, owned by the scanner's user (65532): files 0644 and directories
# 0755, so every user can read them and only the scanner's user can change them. That is
# not read-only to the scanner, and need not be: Trivy opens the DB read-only, and the
# volume belongs to the scanner, whose layout step makes db/trivy when it is missing. It makes
# the volume with the labels tierplan.role=scanner and tierplan.keep=true if it is missing,
# and copies the files in through a container of the scanner image that is created and never
# started, which it removes again. The volume stays: the agent mounts it.
#
# Environment:
#   SCANNER_DB_DIR  a directory holding trivy.db and metadata.json (default
#                   proto/scantest/testdata/trivy-db, the committed test fixture)
#   SCANNER_IMAGE   the scanner image the files are copied through, which must already be on
#                   the engine (default tierplan-scanner:dev, from `make scanner-image`)
#   DOCKER_HOST     the engine to place the DB on: this machine's by default, or a dev swarm
#                   node. Run it once on every node that should scan.
#
# Needs Docker and GNU tar.
set -euo pipefail

cd "$(dirname "$0")/.."

DB_DIR="${SCANNER_DB_DIR:-proto/scantest/testdata/trivy-db}"
IMAGE="${SCANNER_IMAGE:-tierplan-scanner:dev}"
VOLUME="tierplan-scanner"

for f in trivy.db metadata.json; do
  if [ ! -f "${DB_DIR}/${f}" ]; then
    echo "scanner-db-seed: ${DB_DIR}/${f} does not exist; set SCANNER_DB_DIR to a directory holding trivy.db and metadata.json" >&2
    exit 1
  fi
done
if ! docker image inspect "${IMAGE}" >/dev/null 2>&1; then
  echo "scanner-db-seed: the image ${IMAGE} is not on this engine; run \`make scanner-image\` (or set SCANNER_IMAGE)" >&2
  exit 1
fi

STAGE="$(mktemp -d)"
CONTAINER=""
cleanup() {
  if [ -n "${CONTAINER}" ]; then
    docker rm -f "${CONTAINER}" >/dev/null 2>&1 || true
  fi
  rm -rf "${STAGE}"
}
trap cleanup EXIT

mkdir -p "${STAGE}/db/trivy"
cp "${DB_DIR}/trivy.db" "${DB_DIR}/metadata.json" "${STAGE}/db/trivy/"

docker volume create --label tierplan.role=scanner --label tierplan.keep=true "${VOLUME}" >/dev/null
# `docker volume create` returns an existing volume of that name unchanged, so check
# it is the scanner's before copying into it (the agent refuses an unlabelled one too).
role="$(docker volume inspect -f '{{index .Labels "tierplan.role"}}' "${VOLUME}")"
if [ "${role}" != "scanner" ]; then
  echo "scanner-db-seed: the volume ${VOLUME} exists without the label tierplan.role=scanner; it is not the scanner's, so nothing was copied" >&2
  exit 1
fi

# The scanner's own isolation flags, so the seeding container is no wider than the scanner.
CONTAINER="$(docker create \
  --label tierplan.role=scanner --label tierplan.keep=true \
  --network none --read-only --cap-drop ALL --security-opt no-new-privileges \
  --user 65532:65532 --pids-limit 64 \
  --mount "type=volume,src=${VOLUME},dst=/data" \
  "${IMAGE}")"

tar -C "${STAGE}" --owner=65532 --group=65532 --numeric-owner --mode='u=rwX,go=rX' -cf - db |
  docker cp - "${CONTAINER}:/data"

echo "scanner-db-seed: placed ${DB_DIR}/trivy.db and metadata.json in the ${VOLUME} volume as db/trivy/ (image ${IMAGE}, engine ${DOCKER_HOST:-local})"
