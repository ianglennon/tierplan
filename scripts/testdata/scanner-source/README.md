<!--
SPDX-License-Identifier: AGPL-3.0-or-later
SPDX-FileCopyrightText: 2026 The TierPlan Authors
-->

# scanner-source fixtures

Offline inputs for the `scanner-source-*` cases in `scripts/test-scripts.sh`. They let
`scripts/scanner-source.sh --verify-only` check a real signature without the network.
Every file is the unmodified upstream bytes; do not edit them (the tampered case makes
its own altered copy in a scratch directory).

| File | What it is | Where it came from |
|---|---|---|
| `trivy_0.76.2_checksums.txt` | the Trivy v0.76.2 release checksums file | `https://github.com/aquasecurity/trivy/releases/download/v0.76.2/` (Apache-2.0 project) |
| `trivy_0.76.2_checksums.txt.sigstore.json` | its sigstore bundle, signed by the Trivy release workflow at `refs/tags/v0.76.2` | same place |
| `grype_0.122.1_checksums.txt` | the Grype v0.122.1 release checksums file | `https://github.com/anchore/grype/releases/download/v0.122.1/` (Apache-2.0 project) |
| `grype_0.122.1_checksums.txt.sigstore.json` | its sigstore bundle, signed by Anchore's release identity | same place |
| `trusted_root.json` | the public sigstore trusted root (Fulcio and Rekor keys) | the TUF cache of `cosign` (`~/.sigstore/root/tuf-repo-cdn.sigstore.dev/targets/trusted_root.json`) |

The Grype pair is the "signed by another identity" fixture: copied over the Trivy file
names it is a genuine, valid signature that is not by the pinned Trivy identity, so
`scanner-source.sh` must refuse it.

`trusted_root.json` is public key material only. A bundle's certificate is short-lived and
is checked against the time the signature was logged, so these fixtures keep verifying
after the certificate expires, as long as the trusted root still lists the keys of that
time. If sigstore rotates its keys in a way that drops them, refresh the five files from
upstream.
