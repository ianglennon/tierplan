// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package rollout

// ScannerDigest is the index digest of the scanner image that the agents of this release pin.
const ScannerDigest = ""

// pinVerdict is what the digest that an agent reports says about its scanner.
type pinVerdict int

// The verdicts.
const (
	pinMatches pinVerdict = iota + 1
	pinDiffers
	pinNotReported
)

// scannerVerdict judges the digest that an agent of version reports.
func scannerVerdict(string, string) pinVerdict { return 0 }
