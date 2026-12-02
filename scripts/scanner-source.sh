#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-or-later
# SPDX-FileCopyrightText: 2026 The TierPlan Authors
#
# Fetches the Trivy binaries the scanner image is built from and proves they are
# the release that was reviewed (D-14, SC5, T-30-06, T-30-07).
#
# Two checks stand between a download and the image:
#   1. the release's checksums file is verified with `cosign verify-blob` against
#      the pinned signing identity (the Trivy release workflow at this tag) and
#      the GitHub Actions OIDC issuer;
#   2. each tarball's sha256 must equal both the line of that signed checksums
#      file and the constant in this script.
# The build never fetches Trivy from get.trivy.dev, a floating tag or an Action.
#
# The tarballs are written to build/scanner/ under the repository root
# (gitignored). A copy already there with the right hash is kept and not
# downloaded again; one with another hash is removed and the script fails naming
# both hashes. The checksums file and its bundle are small and always fetched
# fresh.
#
# Usage:
#   scripts/scanner-source.sh                 download and verify into build/scanner/
#   scripts/scanner-source.sh --verify-only DIR
#                                             no download: verify DIR as it is;
#                                             tarballs absent from DIR are skipped
#
# SCANNER_SOURCE_TRUSTED_ROOT=<file> (--verify-only only) makes cosign use that
# sigstore trusted root offline, so the committed fixtures verify without the
# network. In the download mode it is ignored with a warning: a build always uses
# sigstore's live trust root.
#
# The directory holding the verified files is printed on standard output;
# messages go to standard error.
set -euo pipefail

VERSION=0.76.2
BASE="https://github.com/aquasecurity/trivy/releases/download/v${VERSION}"
IDENTITY="https://github.com/aquasecurity/trivy/.github/workflows/reusable-release.yaml@refs/tags/v${VERSION}"
ISSUER="https://token.actions.githubusercontent.com"

SHA256_AMD64=bc0fc726e017b8927a62b2d3531d7a84ee01769daf5c99ed866dced54089fdbf
SHA256_ARM64=ab9d51f86e6a5fb936f605faff6b593ac51bc378fff4d3e8b9d58358b9c367c3

CHECKSUMS="trivy_${VERSION}_checksums.txt"
BUNDLE="${CHECKSUMS}.sigstore.json"
TAR_AMD64="trivy_${VERSION}_Linux-64bit.tar.gz"
TAR_ARM64="trivy_${VERSION}_Linux-ARM64.tar.gz"

ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
DIR="$ROOT/build/scanner"
VERIFY_ONLY=0

case "${1:-}" in
  "") ;;
  --verify-only)
    if [ $# -ne 2 ] || [ -z "$2" ]; then
      echo "usage: scanner-source.sh [--verify-only DIR]" >&2
      exit 2
    fi
    VERIFY_ONLY=1
    DIR="$2"
    ;;
  *)
    echo "usage: scanner-source.sh [--verify-only DIR]" >&2
    exit 2
    ;;
esac

if ! command -v cosign >/dev/null 2>&1; then
  echo "scanner-source: cosign is not on PATH; it is needed to verify the signature of the Trivy checksums file" >&2
  exit 1
fi

cosign_extra=()
if [ -n "${SCANNER_SOURCE_TRUSTED_ROOT:-}" ]; then
  if [ "$VERIFY_ONLY" = 1 ]; then
    cosign_extra=(--new-bundle-format --trusted-root "$SCANNER_SOURCE_TRUSTED_ROOT" --offline)
  else
    echo "scanner-source: ignoring SCANNER_SOURCE_TRUSTED_ROOT; a build uses sigstore's live trust root" >&2
  fi
fi

tmp=""
trap '[ -z "$tmp" ] || rm -f "$tmp"' EXIT

# fetch NAME: download $BASE/NAME into $DIR through a temporary file.
fetch() {
  local name=$1
  echo "scanner-source: downloading $BASE/$name" >&2
  tmp=$(mktemp "$DIR/.download.XXXXXX")
  curl --fail --silent --show-error --location --proto '=https' --tlsv1.2 --output "$tmp" "$BASE/$name"
  chmod 0644 "$tmp"
  mv "$tmp" "$DIR/$name"
  tmp=""
}

# check_signature: the checksums file must be signed by the pinned identity.
check_signature() {
  if ! cosign verify-blob \
    --bundle "$DIR/$BUNDLE" \
    --certificate-identity "$IDENTITY" \
    --certificate-oidc-issuer "$ISSUER" \
    ${cosign_extra[@]+"${cosign_extra[@]}"} \
    "$DIR/$CHECKSUMS" >&2; then
    echo "scanner-source: the checksums file is not signed by $IDENTITY" >&2
    exit 1
  fi
}

# check_pin FILE WANT: the signed checksums list must carry the pinned hash.
check_pin() {
  local file=$1 want=$2 listed
  listed=$(awk -v f="$file" '$2 == f || $2 == "*" f { print $1; exit }' "$DIR/$CHECKSUMS")
  if [ "$listed" != "$want" ]; then
    echo "scanner-source: the signed checksums list ${listed:-nothing} for $file, the script pins $want" >&2
    exit 1
  fi
}

# check_tarball FILE WANT: keep a file with the pinned hash, remove one without.
# Returns 0 when the file is present and right, 1 when it is absent.
check_tarball() {
  local file=$1 want=$2 have
  [ -f "$DIR/$file" ] || return 1
  have=$(sha256sum "$DIR/$file" | cut -d' ' -f1)
  if [ "$have" != "$want" ]; then
    echo "scanner-source: $DIR/$file has sha256 $have, want $want; removing it" >&2
    rm -f "$DIR/$file"
    return 2
  fi
  return 0
}

mkdir -p "$DIR"

if [ "$VERIFY_ONLY" = 0 ]; then
  fetch "$CHECKSUMS"
  fetch "$BUNDLE"
else
  for f in "$CHECKSUMS" "$BUNDLE"; do
    if [ ! -f "$DIR/$f" ]; then
      echo "scanner-source: $DIR/$f is missing" >&2
      exit 1
    fi
  done
fi

check_signature
check_pin "$TAR_AMD64" "$SHA256_AMD64"
check_pin "$TAR_ARM64" "$SHA256_ARM64"

failed=0
for pair in "$TAR_AMD64:$SHA256_AMD64" "$TAR_ARM64:$SHA256_ARM64"; do
  file=${pair%%:*}
  want=${pair##*:}
  rc=0
  check_tarball "$file" "$want" || rc=$?
  if [ "$rc" = 2 ]; then
    if [ "$VERIFY_ONLY" = 1 ]; then
      failed=1
      continue
    fi
    # The cached copy was wrong and is gone; the download below replaces it.
    rc=1
  fi
  if [ "$rc" = 1 ]; then
    if [ "$VERIFY_ONLY" = 1 ]; then
      echo "scanner-source: $file is not in $DIR; skipping it" >&2
      continue
    fi
    fetch "$file"
    # The signed list and the pin agree (checked above), so the downloaded
    # bytes are checked against the one value.
    got=$(sha256sum "$DIR/$file" | cut -d' ' -f1)
    if [ "$got" != "$want" ]; then
      echo "scanner-source: the download of $file has sha256 $got, want $want; removing it" >&2
      rm -f "$DIR/$file"
      failed=1
      continue
    fi
  fi
  # One more check on the file that stays, the way the Dockerfile does it.
  (cd "$DIR" && echo "$want  $file" | sha256sum -c - >&2)
done

if [ "$failed" != 0 ]; then
  exit 1
fi
echo "$DIR"
