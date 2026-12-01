#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-or-later
# SPDX-FileCopyrightText: 2026 The TierPlan Authors
#
# Checks the scanner image (`make scanner-image` builds tierplan-scanner:dev) for the
# shape D-14 and SCAN-07 give it:
#
#   - the labels tierplan.role=scanner, tierplan.keep=true and tierplan.trivy.version=0.76.2;
#   - the image runs as 65532:65532 and its entrypoint is `tierplan-scanner idle`;
#   - Trivy runs under the scanner sandbox flags and reports 0.76.2.
#
# Environment: SCANNER_TAG (default tierplan-scanner:dev). Needs Docker. Removes what it
# creates; every container carries the label tierplan.ci.owner (TIERPLAN_CI_OWNER,
# local-<pid> when unset) so `make ci-clean` removes what a cancelled CI job left, and
# the names carry this process id, so two runs on one runner do not collide.
set -euo pipefail

cd "$(dirname "$0")/.."

SCANNER_TAG="${SCANNER_TAG:-tierplan-scanner:dev}"

OWNER_LABEL="tierplan.ci.owner=${TIERPLAN_CI_OWNER:-local-$$}"
WORK="$(mktemp -d)"
CONTAINERS=()
VOLUMES=()

cleanup() {
  local c v
  for c in ${CONTAINERS[@]+"${CONTAINERS[@]}"}; do docker rm -f "${c}" >/dev/null 2>&1 || true; done
  for v in ${VOLUMES[@]+"${VOLUMES[@]}"}; do docker volume rm -f "${v}" >/dev/null 2>&1 || true; done
  rm -rf "${WORK}"
}
trap cleanup EXIT

fail() {
  echo "SCANNER IMAGE SMOKE FAIL: $1" >&2
  exit 1
}

pass() { echo "PASS: $1"; }

docker image inspect "${SCANNER_TAG}" >/dev/null 2>&1 \
  || fail "${SCANNER_TAG} not found; run make scanner-image first"

label() { docker image inspect -f "{{index .Config.Labels \"$2\"}}" "$1"; }

# 1. Labels, user and entrypoint.
[ "$(label "${SCANNER_TAG}" tierplan.role)" = "scanner" ] || fail "label tierplan.role is not scanner"
[ "$(label "${SCANNER_TAG}" tierplan.keep)" = "true" ] || fail "label tierplan.keep is not true"
[ "$(label "${SCANNER_TAG}" tierplan.trivy.version)" = "0.76.2" ] || fail "label tierplan.trivy.version is not 0.76.2"
pass "the labels name the role, the janitor exemption and the Trivy version"

user="$(docker image inspect -f '{{.Config.User}}' "${SCANNER_TAG}")"
[ "${user}" = "65532:65532" ] || fail "the image runs as '${user}', want 65532:65532"
entry="$(docker image inspect -f '{{json .Config.Entrypoint}}' "${SCANNER_TAG}")"
[ "${entry}" = '["/usr/local/bin/tierplan-scanner","idle"]' ] || fail "the entrypoint is ${entry}"
pass "the image runs as 65532:65532 with entrypoint tierplan-scanner idle"

# 2. Trivy under the sandbox flags. Output is taken after docker run has ended.
name="tierplan-scanner-smoke-$$-version"
CONTAINERS+=("${name}")
out="$(docker run --rm --label "${OWNER_LABEL}" --name "${name}" --network none --read-only --cap-drop ALL \
  --security-opt no-new-privileges --entrypoint /usr/local/bin/trivy "${SCANNER_TAG}" --version 2>&1)" \
  || fail "trivy --version did not run: ${out}"
printf '%s\n' "${out}" | grep -qx 'Version: 0.76.2' || fail "trivy --version printed '${out}', want a Version: 0.76.2 line"
pass "trivy prints Version: 0.76.2"

echo "scanner image smoke: ok"
