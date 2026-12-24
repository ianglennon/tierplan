// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

// Package release is TierPlan's check for new releases of itself: which builds look for one, which
// images make a release, which versions count and whether an image is signed as that release.
//
// A version is written with its v here, as the release tag is (v0.4.0). Only the tag of an image
// is without it, and TagOf makes that form.
package release

import "github.com/ianglennon/tierplan/internal/agents"

// repositoryURL is the source TierPlan's releases are built from and signed for.
const repositoryURL = "https://github.com/ianglennon/tierplan"

// Why a build does not check for releases.
const (
	// UnavailableNotRelease is a development, snapshot or edge build: it has no version a release
	// could be newer than.
	UnavailableNotRelease = "not_release"
	// UnavailableOtherSource is a build of another source, a fork for example: the releases here
	// are not its releases.
	UnavailableOtherSource = "other_source"
)

// Build is the running build, as far as the release check looks at it.
type Build struct {
	// Version is the running version, with its v for a release and as it was built otherwise.
	Version string
	// Unavailable says why this build does not check for releases; it is empty when it does. No
	// setting changes it (D-01).
	Unavailable string
}

// BuildFrom is the build that reports version and names sourceURL as its source
// (buildinfo.Version and buildinfo.SourceURL). What a release is, is agents.ReleaseTag's rule.
func BuildFrom(version, sourceURL string) Build {
	b := Build{Version: version}
	tag, isRelease := agents.ReleaseTag(version)
	if isRelease {
		b.Version = "v" + tag
	}
	switch {
	case sourceURL != repositoryURL:
		b.Unavailable = UnavailableOtherSource
	case !isRelease:
		b.Unavailable = UnavailableNotRelease
	}
	return b
}
