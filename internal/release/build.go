// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

// Package release is TierPlan's check for new releases of itself.
package release

// Why a build does not check for releases.
const (
	UnavailableNotRelease  = "not_release"
	UnavailableOtherSource = "other_source"
)

// Build is the running build, as far as the release check looks at it.
type Build struct {
	Version     string
	Unavailable string
}

// BuildFrom is not written yet.
func BuildFrom(string, string) Build { return Build{} }
