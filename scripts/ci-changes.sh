#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# SPDX-FileCopyrightText: 2026 The TierPlan Authors
#
# Change-set classifier for the CI workflow (quick task 261214-vb2). It decides
# whether a change set is prose only, so the "changes" job can skip the full suite
# and run only the checks that read prose (make docs-check).
#
# Usage: scripts/ci-changes.sh BASE HEAD
#
# Output contract:
#   stdout  exactly one line, code=true or code=false (the job tees it into
#           GITHUB_OUTPUT, so the log shows the decision)
#   stderr  one reason line starting "ci-changes:"
#   exit    0 for every classification; 2 only when the argument count is not 2
#
# The diff is three-dot (BASE...HEAD, from the merge base), so a pull request is
# compared from where it left main, and a main that moved on since does not count.
# Renames are listed as a delete plus an add (--no-renames), so a file moved out of
# a code path is seen under its old path.
#
# A change set is prose only when EVERY changed path is on the allowlist:
#   docs/*.md, at any depth     a page of the guides (case's * also matches "/")
#   docs/*.png, jpg, jpeg, gif, svg, webp
#                               an image of a page; nothing reads it
#   README.md, CONTRIBUTING.md, CODE_OF_CONDUCT.md, SECURITY.md
#                               the four top-level prose files
# Everything else is code, including a .md anywhere else (notes/NOTICE.md) and a
# non-markdown file under docs/ (docs/proxy/nginx.conf is a proxy configuration the
# smoke runs).
#
# The exception list holds the prose files a job OUTSIDE make docs-check reads:
#   docs/reverse-proxy.md       scripts/proxy-smoke.sh greps each line of docs/proxy/*
#                               in it, inside the smoke itself (the proxy-smoke job,
#                               skipped on the fast path)
#   docs/homepage.md            scripts/homepage-smoke.sh takes the widget's YAML from
#                               it and runs that YAML in a real Homepage; the smoke is
#                               a step of the e2e job, which the fast path skips (D-32)
# A doc that a job outside make docs-check starts to read goes on the exception list
# in the same change.
#
# Why the other docs that checks read are NOT exceptions: on a prose-only change the
# docs job (make docs-check) runs every check that reads prose. That is the TestDocs*
# Go tests (README.md, https.md, ingress.md, install-in-swarm.md, agent.md,
# permissions.md, token-routes.md, api.md, homepage.md, access.md, threat-model.md, and
# every page under docs/ for banned strings), the
# *.docs.test.* web tests (vulnerabilities.md) and the quarantine check (testing.md).
# gen-check's prose inputs, permissions.md and token-routes.md, are each compared by a
# TestDocs test too. No test compares the README's docker run with
# docker-run-snippet.ts, and nothing reads release-checklist.md.
#
# Fail safe: a doubt runs everything. These all give code=true:
#   an empty or all-zero base (the first push of a branch)
#   a base or head that is not in the clone (after a force-push)
#   a shallow clone, and a directory that is not a work tree
#   no merge base, a git diff that fails, and an empty list of changed paths (an
#   empty commit is usually a deliberate re-trigger)
set -uo pipefail

if [ "$#" -ne 2 ]; then
  echo "usage: $0 BASE HEAD" >&2
  exit 2
fi
base="$1"
head="$2"

# fail_safe REASON: every failure still prints a code line, so there is no set -e.
fail_safe() {
  echo "ci-changes: cannot classify ($1); running everything" >&2
  echo "code=true"
  exit 0
}

# is_prose PATH: 0 when the path is on the allowlist and not on the exception list.
is_prose() {
  case "$1" in
    docs/reverse-proxy.md) return 1 ;;
    docs/homepage.md) return 1 ;;
    docs/*.md | README.md | CONTRIBUTING.md | CODE_OF_CONDUCT.md | SECURITY.md) return 0 ;;
    docs/*.png | docs/*.jpg | docs/*.jpeg | docs/*.gif | docs/*.svg | docs/*.webp) return 0 ;;
    *) return 1 ;;
  esac
}

# An empty base, or one made only of zeros, is git's "no previous commit".
if [ -z "${base//0/}" ]; then
  fail_safe "no base commit"
fi

if [ "$(git rev-parse --is-inside-work-tree 2>/dev/null)" != "true" ]; then
  fail_safe "not inside a git work tree"
fi

shallow="$(git rev-parse --is-shallow-repository 2>/dev/null)" || fail_safe "cannot tell whether the clone is shallow"
if [ "${shallow}" != "false" ]; then
  fail_safe "shallow clone"
fi

git cat-file -e "${base}^{commit}" 2>/dev/null || fail_safe "base ${base} is not in this clone"
git cat-file -e "${head}^{commit}" 2>/dev/null || fail_safe "head ${head} is not in this clone"
git merge-base "${base}" "${head}" >/dev/null 2>&1 || fail_safe "no merge base"

list="$(mktemp)" || fail_safe "cannot create a temporary file"
trap 'rm -f "${list}"' EXIT

# The exit status is checked directly: a failure inside a process substitution would
# not stop the script, and a diff that cannot be computed must never read as empty.
if ! git diff --name-only --no-renames -z "${base}...${head}" >"${list}" 2>/dev/null; then
  fail_safe "git diff failed"
fi
if [ ! -s "${list}" ]; then
  fail_safe "no changed paths"
fi

count=0
while IFS= read -r -d '' path; do
  count=$((count + 1))
  if ! is_prose "${path}"; then
    echo "ci-changes: code changed: ${path}" >&2
    echo "code=true"
    exit 0
  fi
done <"${list}"

echo "ci-changes: only prose changed (${count} paths)" >&2
echo "code=false"
