// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulns

import "time"

// IgnoreSet is the ignores that apply to one environment at one moment, grouped by upper-cased vulnerability ID so that
// matching a finding costs one map lookup plus the few ignores of that ID. The zero value matches nothing.
type IgnoreSet struct {
	byID map[string][]Ignore
}

// NewIgnoreSet keeps the ignores that apply to envID at now: those of that environment or of every environment (EnvID "")
// that are Active(now). An ignore of another environment never enters the set (D-10).
func NewIgnoreSet(ignores []Ignore, envID string, now time.Time) IgnoreSet {
	set := IgnoreSet{byID: make(map[string][]Ignore)}
	for _, ig := range ignores {
		if ig.EnvID != "" && ig.EnvID != envID {
			continue
		}
		if !ig.Active(now) {
			continue
		}
		key := asciiUpper(ig.VulnID)
		set.byID[key] = append(set.byID[key], ig)
	}
	return set
}

// Match returns a copy of the ignore that applies to a finding, or nil. An ignore matches when its vulnerability ID equals
// vulnID ignoring ASCII case, its Pkg is empty or equal to pkg, and its Repository is empty or one of repositories (D-09,
// D-10). When several match, the most specific wins (VPOL-03): package and repository, then repository only, then package
// only, then neither; an environment ignore before an all-environment one; then the lower ID.
func (s IgnoreSet) Match(vulnID, pkg string, repositories []string) *Ignore {
	var best *Ignore
	bestRank := -1
	candidates := s.byID[asciiUpper(vulnID)]
	for i := range candidates {
		ig := &candidates[i]
		if ig.Pkg != "" && ig.Pkg != pkg {
			continue
		}
		if ig.Repository != "" && !containsString(repositories, ig.Repository) {
			continue
		}
		rank := specificity(*ig)
		if best == nil || rank > bestRank || (rank == bestRank && ig.ID < best.ID) {
			best, bestRank = ig, rank
		}
	}
	if best == nil {
		return nil
	}
	c := *best
	return &c
}

// specificity ranks a matching ignore: the package and repository narrowing in the high bits, the environment scope below
// them, so that a larger rank is a more specific ignore.
func specificity(ig Ignore) int {
	r := 0
	if ig.Pkg != "" {
		r += 2
	}
	if ig.Repository != "" {
		r += 4
	}
	r *= 2
	if ig.EnvID != "" {
		r++
	}
	return r
}

func containsString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}
