// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package release

import (
	"slices"
	"testing"
)

func TestCandidates(t *testing.T) {
	// As a registry may list them: in push order, with the tags that are no release beside them.
	tags := []string{
		"0.4", "edge", "0.9.0", "0.10.0", "0.10.1-rc.1", "0.4.0", "0.3.0", "0.2.9", "00.5.0", "v0.6.0", "sha256-ab",
	}
	all := []string{"v0.10.0", "v0.9.0", "v0.4.0"}

	rows := []struct {
		name    string
		tags    []string
		running string
		max     int
		want    []string
	}{
		// 0.3.0 is the running version and is not offered to itself (REL-03 adjacency).
		{"newest first", tags, "v0.3.0", 0, all},
		{"at most two", tags, "v0.3.0", 2, all[:2]},
		{"the next patch above the running one", []string{"0.3.0", "0.3.1"}, "v0.3.0", 0, []string{"v0.3.1"}},
		// The registry's order does not matter: 0.10.0 is above 0.9.0 (REL-03 ordering).
		{"listed the other way round", []string{"0.9.0", "0.10.0"}, "v0.3.0", 0, []string{"v0.10.0", "v0.9.0"}},
		{"a tag listed twice", []string{"0.4.0", "0.4.0"}, "v0.3.0", 0, []string{"v0.4.0"}},
		{"a release above its pre-release", []string{"0.5.0"}, "v0.5.0-rc.1", 0, []string{"v0.5.0"}},
		{"no tags", nil, "v0.3.0", 0, nil},
		{"no plain version", []string{"0.4", "edge", "v0.6.0", "0.5.0-rc.1", "sha256-ab"}, "v0.3.0", 0, nil},
		{"a tag with something around it", []string{"0.5.0 ", " 0.5.0", "0.5.0\n", "0.5.0+1", "0.5.0.1"}, "v0.3.0", 0, nil},
		// semver puts anything above a version it cannot read, so a running version like that
		// would be offered every tag, older ones included.
		{"a running version that is none", tags, "dev", 0, nil},
		{"a running version without its v", tags, "0.3.0", 0, nil},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			if got := Candidates(row.tags, row.running, row.max); !slices.Equal(got, row.want) {
				t.Errorf("Candidates(%q, %q, %d) = %q, want %q", row.tags, row.running, row.max, got, row.want)
			}
		})
	}

	if got := TagOf("v0.10.0"); got != "0.10.0" {
		t.Errorf("TagOf = %q, want 0.10.0", got)
	}
}
