// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package rollout

import "regexp"

// ScannerDigest is the index digest of the scanner image that the agents of this release pin (D-21). It is written twice,
// here and in agent/internal/scan/pin/scanner.pin.json, because the server cannot import the agent's module; a test holds
// the two equal. A rollout is carried out by the new server, so this is the pin of the version it brings: it is never
// written into a row at the start (D-47).
const ScannerDigest = "sha256:8c136997a330e3d4d54e68b2fdcc93c76e317c07a54f12dbb61d550b9bd2b816"

// pinVerdict is what the digest that an agent reports says about its scanner.
type pinVerdict int

// The verdicts.
const (
	pinMatches pinVerdict = iota + 1
	pinDiffers
	pinNotReported
)

// releaseVersion is a version that a release has, and snapshot one that goreleaser gives a build of the main branch.
var (
	releaseVersion = regexp.MustCompile(`^v?\d+\.\d+\.\d+(-[0-9A-Za-z.-]+)?$`)
	snapshot       = regexp.MustCompile(`-snapshot(?:[.-]|$)`)
)

// scannerVerdict judges the digest that an agent of version reports. An agent that reports none is noted and fails
// nothing. A development or snapshot build can be told to use another scanner, so its digest is not compared.
func scannerVerdict(version, reported string) pinVerdict {
	switch {
	case reported == "":
		return pinNotReported
	case !releaseVersion.MatchString(version) || snapshot.MatchString(version) || reported == ScannerDigest:
		return pinMatches
	}
	return pinDiffers
}
