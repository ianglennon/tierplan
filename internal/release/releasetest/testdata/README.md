<!--
SPDX-License-Identifier: Apache-2.0
SPDX-FileCopyrightText: 2026 The TierPlan Authors
-->

# Release fixtures

The signatures of TierPlan's own v0.4.0 release, so that release verification is tested
offline with the options production uses. Everything here was read on 2026-12-24, once,
anonymously, from the public registry (`ghcr.io`) and, for the notes, from the public
GitHub API. No test reads either of them again. Do not edit any file.

| File | What it is | Where it came from |
|---|---|---|
| `v0.4.0/objects/` | one file per registry object: for each of the four images (`tierplan`, `tierplan-agent`, `tierplan-ingress`, `tierplan-keepalived`) the index manifest of tag `0.4.0`, the referrer index, the two referrer manifests and the two cosign bundles | `ghcr.io/ianglennon/<image>` |
| `v0.4.0/refs.json` | per repository, the digest behind tag `0.4.0` and behind the fallback tag `sha256-<hex of the index digest>`, which is the referrer index (GHCR has no referrers API) | the same requests |
| `v0.4.0/notes.md` | the `body` field of the v0.4.0 release, the real release notes | `https://api.github.com/repos/ianglennon/tierplan/releases/tags/v0.4.0` |
| `trusted_root.json` | the public sigstore trusted root | a copy of `scripts/testdata/scanner-source/trusted_root.json` |

## Checking them

Each file under `v0.4.0/objects/` is stored byte for byte under the 64 hex digits of its
sha256, so its name proves its content. From this directory:

```sh
for f in v0.4.0/objects/*; do
  [ "$(sha256sum < "$f" | cut -d' ' -f1)" = "${f##*/}" ] || echo "BAD $f"
done
```

The four index digests are also what `refs.json` names, and `TestFixturesMatchTheirNames`
runs the same check in CI.

## Why real files

The production verifier asks for a transparency log entry, an observer timestamp and a
signed certificate timestamp. Sigstore's test CA issues certificates without the last one,
so bundles made by it cannot pass those options, and a test with looser options would not
test what ships. Old bundles keep verifying: a signature is checked against the time it was
logged, not against today.

## The two trusted roots

`trusted_root.json` here is **frozen**: it is never refreshed, so that refreshing the other
one can never break a test. `internal/release/trusted_root.json` is the copy that is built
into the server as the fallback for an install that cannot reach the Sigstore mirror, and
that one is refreshed at a release. The two were the same file on the day of capture.
