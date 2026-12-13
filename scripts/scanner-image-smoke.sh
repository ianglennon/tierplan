#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# SPDX-FileCopyrightText: 2026 The TierPlan Authors
#
# Checks the scanner image (`make scanner-image` builds tierplan-scanner:dev) for the
# shape D-14 and SCAN-07 give it:
#
#   - the labels tierplan.role=scanner, tierplan.keep=true and tierplan.trivy.version=0.76.2;
#   - the image runs as 65532:65532 and its entrypoint is `tierplan-scanner idle`;
#   - Trivy runs under the scanner sandbox flags and reports 0.76.2;
#   - the image has no shell;
#   - `selfcheck` under the D-14 flags reports uid 65532, only the lo interface, no Docker
#     socket, a read-only root and the pids limit, so the sandbox is proven from inside;
#   - `idle` on a fresh named volume creates the layout (owned so that 65532 can write it)
#     and stops with exit code 0 on docker stop (SIGTERM handled, not killed);
#   - the licence text, the notice and the SBOM entry (tierplan-scanner.spdx.json) are in the image with a size above zero
#     (names and sizes from the archive docker cp makes, never contents), and the SBOM entry
#     is SPDX 2.3, declares Trivy 0.76.2 as Apache-2.0 and the wrapper as Apache-2.0, each
#     declared and concluded (two lines of each, D-05, D-07);
#   - the image label org.opencontainers.image.licenses is Apache-2.0 and /licenses/tierplan/
#     holds TierPlan's LICENSE and NOTICE (scripts/image-licence-files.sh, D-03, D-06);
#   - with SCANNER_MULTIARCH=1, tierplan-scanner:dev-amd64 and :dev-arm64 (make
#     scanner-image-multiarch) have the architecture they name, and the trivy and
#     tierplan-scanner binaries in each are ELF files for that machine (e_machine 0x3e or
#     0xb7). The arm64 image is only inspected, never run (no arm64 host, SCAN-07).
#
# Environment: SCANNER_TAG (default tierplan-scanner:dev), SCANNER_MULTIARCH (set to 1 to
# check the two architecture variants too). Needs Docker and tar. Removes what it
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

# 3. No shell: the entrypoint override must fail to start.
name="tierplan-scanner-smoke-$$-noshell"
CONTAINERS+=("${name}")
if docker run --rm --label "${OWNER_LABEL}" --name "${name}" --entrypoint /bin/sh "${SCANNER_TAG}" -c true >/dev/null 2>&1; then
  fail "the image has a shell: /bin/sh ran"
fi
pass "there is no shell in the image"

# The flags the agent starts the scanner container with (D-14).
SANDBOX=(--network none --read-only --cap-drop ALL --security-opt no-new-privileges
  --memory 512m --memory-swap 512m --pids-limit 256 --user 65532:65532
  --tmpfs /home/nonroot:rw,size=8m,mode=1777)

# 4. selfcheck under those flags: the sandbox seen from inside.
name="tierplan-scanner-smoke-$$-selfcheck"
CONTAINERS+=("${name}")
report="$(docker run --rm --label "${OWNER_LABEL}" --name "${name}" "${SANDBOX[@]}" \
  --entrypoint /usr/local/bin/tierplan-scanner "${SCANNER_TAG}" selfcheck 2>&1)" \
  || fail "selfcheck did not run: ${report}"
case "${report}" in *'"uid":65532,'*) ;; *) fail "selfcheck: the uid is not 65532: ${report}" ;; esac
case "${report}" in *'"gid":65532,'*) ;; *) fail "selfcheck: the gid is not 65532: ${report}" ;; esac
case "${report}" in *'"interfaces":["lo"]'*) ;; *) fail "selfcheck: the interfaces are not only lo: ${report}" ;; esac
case "${report}" in *'"dockerSocket":false'*) ;; *) fail "selfcheck: a Docker socket is visible: ${report}" ;; esac
case "${report}" in *'"readOnlyRoot":true'*) ;; *) fail "selfcheck: the root is writable: ${report}" ;; esac
case "${report}" in *'"pidsMax":"256"'*) ;; *) fail "selfcheck: the pids limit is not 256: ${report}" ;; esac
pass "selfcheck: uid 65532, interfaces [lo], dockerSocket false, readOnlyRoot true, pidsMax 256"

# 5. idle on a fresh named volume: the layout appears, owned so 65532 can write it, and
#    docker stop ends it cleanly. The volume carries the scanner role label the agent gives it.
vol="tierplan-scanner-smoke-$$-data"
name="tierplan-scanner-smoke-$$-idle"
VOLUMES+=("${vol}")
CONTAINERS+=("${name}")
docker volume create --label "${OWNER_LABEL}" --label tierplan.role=scanner "${vol}" >/dev/null \
  || fail "could not create the volume"
docker run -d --label "${OWNER_LABEL}" --name "${name}" "${SANDBOX[@]}" -v "${vol}:/data" "${SCANNER_TAG}" >/dev/null \
  || fail "could not start the scanner container"

layout_ok=0
for _ in $(seq 1 50); do
  [ "$(docker inspect -f '{{.State.Running}}' "${name}")" = "true" ] || fail "idle exited while starting: $(docker logs "${name}" 2>&1 | tail -n 5)"
  if docker cp "${name}:/data" - 2>/dev/null | tar -tvf - >"${WORK}/data-listing" 2>/dev/null \
    && grep -q ' data/jobs/$' "${WORK}/data-listing"; then
    layout_ok=1
    break
  fi
  sleep 0.2
done
[ "${layout_ok}" = 1 ] || fail "idle did not create the layout on the volume"
for d in data/db/trivy/ data/db/staging/ data/cache/ data/jobs/; do
  grep -q " ${d}\$" "${WORK}/data-listing" || fail "the volume has no ${d}: $(cat "${WORK}/data-listing")"
done
for l in data/cache/db data/cache/java-db; do
  grep -q "^l.* ${l} -> " "${WORK}/data-listing" || fail "the volume has no symlink ${l}: $(cat "${WORK}/data-listing")"
done
# Owners come from docker cp as uid/gid: everything idle made belongs to 65532.
if awk '$2 != "65532/65532" && $6 ~ /^data\// { bad = 1 } END { exit !bad }' "${WORK}/data-listing"; then
  fail "something on the volume is not owned by 65532/65532: $(cat "${WORK}/data-listing")"
fi
pass "idle created db/trivy, db/staging, cache/db, cache/java-db and jobs on a fresh volume, owned by 65532"

docker stop -t 10 "${name}" >/dev/null || fail "docker stop failed"
code="$(docker inspect -f '{{.State.ExitCode}}' "${name}")"
[ "${code}" = "0" ] || fail "idle exited with ${code} on docker stop, want 0 (SIGTERM handled, not killed)"
pass "idle stops cleanly on docker stop (exit code 0)"

# 6. The licence text, the notice and the SBOM entry, from the listing of the archive docker cp makes of
#    a container that was created and never started.
name="tierplan-scanner-smoke-$$-files"
CONTAINERS+=("${name}")
docker create --label "${OWNER_LABEL}" --name "${name}" "${SCANNER_TAG}" >/dev/null \
  || fail "could not create a container from ${SCANNER_TAG}"
docker cp "${name}:/" - | tar -tvf - >"${WORK}/listing" || fail "could not list the image filesystem"
awk '{ n = $6; sub(/^\.?\/?/, "/", n); print $3, n }' "${WORK}/listing" >"${WORK}/sizes"
SBOM=/usr/share/tierplan/sbom/tierplan-scanner.spdx.json
for f in /licenses/trivy/LICENSE /usr/share/doc/tierplan-scanner/NOTICE.md "${SBOM}"; do
  size="$(awk -v f="${f}" '$2 == f { print $1; exit }' "${WORK}/sizes")"
  [ -n "${size}" ] || fail "${f} is missing from the image"
  [ "${size}" -gt 0 ] || fail "${f} is empty"
  pass "${f} is in the image (${size} bytes)"
done
# The SBOM entry is the one file whose content is read: the licence claim is the point of it.
docker cp "${name}:${SBOM}" - | tar -xO >"${WORK}/sbom.json" || fail "could not read ${SBOM} out of the image"
for want in '"spdxVersion": "SPDX-2.3"' '"versionInfo": "0.76.2"' '"licenseDeclared": "Apache-2.0"'; do
  grep -qF -- "${want}" "${WORK}/sbom.json" || fail "${SBOM} lacks ${want}"
  pass "${SBOM} has ${want}"
done
# Trivy and the wrapper are two packages, each Apache-2.0: the single match above is met by
# Trivy alone, so count the lines (D-07).
for field in licenseDeclared licenseConcluded; do
  n="$(grep -cF -- "\"${field}\": \"Apache-2.0\"" "${WORK}/sbom.json" || true)"
  [ "${n}" = "2" ] || fail "${SBOM} has ${n} ${field} Apache-2.0 lines, want 2 (Trivy and the wrapper)"
  pass "${SBOM} has two ${field} Apache-2.0 lines (Trivy and the wrapper)"
done

# TierPlan's own licence and notice, and the label, by the helper every image smoke shares.
scripts/image-licence-files.sh "${SCANNER_TAG}" Apache-2.0 || fail "the licence files check failed for ${SCANNER_TAG}"

# 7. The two architecture variants, from `make scanner-image-multiarch`.
if [ "${SCANNER_MULTIARCH:-}" = "1" ]; then
  for pair in amd64:3e arm64:b7; do
    arch="${pair%%:*}"
    want="${pair##*:}"
    tag="tierplan-scanner:dev-${arch}"
    docker image inspect "${tag}" >/dev/null 2>&1 || fail "${tag} not found; run make scanner-image-multiarch first"
    got="$(docker image inspect -f '{{.Architecture}}' "${tag}")"
    [ "${got}" = "${arch}" ] || fail "${tag} has architecture ${got}, want ${arch}"
    name="tierplan-scanner-smoke-$$-elf-${arch}"
    CONTAINERS+=("${name}")
    docker create --platform "linux/${arch}" --label "${OWNER_LABEL}" --name "${name}" "${tag}" >/dev/null 2>&1 \
      || fail "could not create a container from ${tag}"
    for bin in trivy tierplan-scanner; do
      docker cp "${name}:/usr/local/bin/${bin}" "${WORK}/${arch}-${bin}" >/dev/null || fail "could not copy ${bin} out of ${tag}"
      # An ELF file starts with 7f 'E' 'L' 'F'; e_machine is the little-endian half-word at offset 18.
      [ "$(od -An -tx1 -N4 "${WORK}/${arch}-${bin}" | tr -d ' \n')" = "7f454c46" ] || fail "${tag}: ${bin} is not an ELF file"
      machine="$(od -An -tx1 -j18 -N2 "${WORK}/${arch}-${bin}" | tr -d ' \n')"
      [ "${machine}" = "${want}00" ] || fail "${tag}: ${bin} has e_machine 0x${machine}, want 0x${want}00"
      pass "${tag}: ${bin} is an ELF file for ${arch} (e_machine 0x${want})"
    done
    docker rm -f "${name}" >/dev/null 2>&1 || true
  done
fi

echo "scanner image smoke: ok"
