// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package release

import (
	"regexp"
	"slices"
	"strings"

	"golang.org/x/mod/semver"
)

// plainVersionTag is an image tag that names one release: three numbers without leading zeros and
// nothing else. It is asked before semver is, which reads 0.4 as a version too (D-09).
var plainVersionTag = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)

// Candidates are the releases among tags that are newer than running, highest first and at most
// max of them (0 means all). A pre-release is never one. It is empty when running is no version
// with a v: semver puts every version above one it cannot read, which would offer older releases.
func Candidates(tags []string, running string, max int) []string {
	if !semver.IsValid(running) {
		return nil
	}
	var out []string
	for _, tag := range tags {
		if !plainVersionTag.MatchString(tag) {
			continue
		}
		if v := "v" + tag; semver.Compare(v, running) > 0 {
			out = append(out, v)
		}
	}
	slices.SortFunc(out, func(a, b string) int { return semver.Compare(b, a) })
	out = slices.Compact(out)
	if max > 0 && len(out) > max {
		out = out[:max]
	}
	return out
}

// TagOf is the image tag of version: version without its v.
func TagOf(version string) string {
	return strings.TrimPrefix(version, "v")
}
