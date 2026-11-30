#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-or-later
# SPDX-FileCopyrightText: 2026 The TierPlan Authors
#
# Regenerates the small Trivy database the offline scan tests use (D-20), and checks it
# against the real scanner. NEEDS THE NETWORK for the source database download, is run BY
# HAND, and is never run by CI: CI scans offline with the committed files.
#
# Usage:
#   scripts/scan-fixture-db.sh [--out DIR] [--fresh]    generate into DIR, then verify DIR
#   scripts/scan-fixture-db.sh --verify [--dir DIR]     verify only (no network needed)
#
# --out DIR   where trivy-db/, java-db/ and fixture-db.provenance.json are written
#             (default proto/scantest/testdata)
# --fresh     download the source database again instead of reusing the cache
# --dir DIR   the directory --verify reads (default proto/scantest/testdata)
#
# Generation: the pinned Trivy image downloads the full vulnerability database once into
# ${XDG_CACHE_HOME:-$HOME/.cache}/tierplan/trivydb-src (reused while present), then the
# nested module scripts/trivydb-trim copies out only the advisories of the fixture's
# package, and writes the Java DB stub (Trivy refuses --skip-java-db-update with no Java
# DB present).
#
# Verification: the pinned Trivy runs on the fixture image with the network off, a
# read-only root, no capabilities, uid 65532 and only the files under DIR (copied to a
# temp dir, mounted read-only). Its report, normalised, must equal
# proto/scantest/testdata/trivy-report.json. Exit 1 on any difference.
set -euo pipefail

cd "$(dirname "$0")/.."
ROOT=$PWD
TESTDATA=$ROOT/proto/scantest/testdata

# Trivy v0.76.2 (SC5), by index digest. Never a floating tag.
TRIVY_VERSION=0.76.2
TRIVY_IMAGE=ghcr.io/aquasecurity/trivy@sha256:8f6bb947dbc528902e11f2f5be52f7b519f6a39d5d148f41166f2040499768fb

# The fixture image (proto/scantest) is alpine 3.12.12 with zlib 1.2.12-r0.
OS_BUCKET="alpine 3.12"
PACKAGE=zlib

SRC_CACHE=${XDG_CACHE_HOME:-$HOME/.cache}/tierplan/trivydb-src

mode=generate
out=$TESTDATA
dir=$TESTDATA
fresh=0
while [ "$#" -gt 0 ]; do
  case "$1" in
    --verify) mode=verify ;;
    --fresh) fresh=1 ;;
    --out) out=${2:?--out needs a directory}; shift ;;
    --dir) dir=${2:?--dir needs a directory}; shift ;;
    -h | --help) sed -n '5,28p' "$0"; exit 0 ;;
    *) echo "scan-fixture-db.sh: unknown argument $1" >&2; exit 2 ;;
  esac
  shift
done

trim() { go -C "$ROOT/scripts/trivydb-trim" run . "$@"; }

generate() {
  local outdir
  mkdir -p "$out"
  outdir=$(cd "$out" && pwd)

  if [ "$fresh" = 1 ]; then
    rm -rf "$SRC_CACHE"
  fi
  if [ ! -f "$SRC_CACHE/db/trivy.db" ] || [ ! -f "$SRC_CACHE/db/metadata.json" ]; then
    echo "downloading the Trivy database with $TRIVY_IMAGE"
    mkdir -p "$SRC_CACHE"
    docker run --rm --user "$(id -u):$(id -g)" -e HOME=/tmp -v "$SRC_CACHE:/cache" \
      "$TRIVY_IMAGE" --cache-dir /cache image --download-db-only
  fi

  trim trim -src "$SRC_CACHE/db/trivy.db" -src-meta "$SRC_CACHE/db/metadata.json" \
    -out "$outdir" -bucket "$OS_BUCKET" -pkg "$PACKAGE" \
    -trivy-version "$TRIVY_VERSION" -trivy-image "$TRIVY_IMAGE" \
    -generator "scripts/scan-fixture-db.sh"
  trim javastub -out "$outdir"
}

verify() {
  local srcdir work rc=0
  srcdir=$(cd "$dir" && pwd)
  for f in trivy-db/trivy.db trivy-db/metadata.json java-db/trivy-java.db java-db/metadata.json; do
    [ -f "$srcdir/$f" ] || { echo "scan-fixture-db.sh: $srcdir/$f is missing" >&2; return 1; }
  done

  work=$(mktemp -d)
  # The scanner (uid 65532) leaves files this user cannot remove, so the scratch
  # directory is emptied by a throwaway container before the rest is removed.
  # shellcheck disable=SC2064
  trap "docker run --rm --network none --user 0 --entrypoint rm -v '$work:/w' '$TRIVY_IMAGE' -rf /w/scratch >/dev/null 2>&1 || true; rm -rf '$work'" RETURN
  chmod 755 "$work"
  mkdir -p "$work/db" "$work/java-db" "$work/scratch/tmp"
  cp "$srcdir/trivy-db/trivy.db" "$srcdir/trivy-db/metadata.json" "$work/db/"
  cp "$srcdir/java-db/trivy-java.db" "$srcdir/java-db/metadata.json" "$work/java-db/"
  chmod 755 "$work/db" "$work/java-db"
  chmod 644 "$work"/db/* "$work"/java-db/*
  # The scanner runs as uid 65532 and writes its analysis cache into /tmp/c.
  chmod 777 "$work/scratch" "$work/scratch/tmp"

  trim fixture-tar -o "$work/scratch/in.tar"
  chmod 644 "$work/scratch/in.tar"

  docker run --rm --network none --read-only --cap-drop ALL \
    --security-opt no-new-privileges --user 65532:65532 \
    -e HOME=/tmp/c/home -e TMPDIR=/tmp/c/tmp \
    -v "$work/scratch:/tmp/c" \
    -v "$work/db:/tmp/c/db:ro" -v "$work/java-db:/tmp/c/java-db:ro" \
    "$TRIVY_IMAGE" --cache-dir /tmp/c image --input /tmp/c/in.tar \
    --skip-db-update --skip-java-db-update --offline-scan \
    --scanners vuln --format json --quiet \
    >"$work/report.json" 2>"$work/scan.err" || rc=$?
  if [ "$rc" -ne 0 ]; then
    echo "scan-fixture-db.sh: the offline scan exited $rc" >&2
    cat "$work/scan.err" >&2
    return 1
  fi

  trim normalise <"$work/report.json" >"$work/report.norm.json"
  if ! diff -u "$TESTDATA/trivy-report.json" "$work/report.norm.json"; then
    echo "scan-fixture-db.sh: the offline scan of the fixture differs from proto/scantest/testdata/trivy-report.json" >&2
    return 1
  fi
  echo "scan-fixture-db.sh: offline Trivy $TRIVY_VERSION scan of the fixture matches the canned report ($srcdir)"
}

if [ "$mode" = generate ]; then
  generate
  dir=$out
fi
verify
