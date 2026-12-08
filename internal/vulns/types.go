// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulns

import "time"

// The range of a threshold in tenths: CVSS 0.1 to 10.0 (D-05).
const (
	MinThreshold = 1
	MaxThreshold = 100
)

// Thresholds are the two score thresholds of a policy, in tenths of a CVSS point. Both are inclusive: a finding counts when
// its score is at or above the value (D-05). The type is comparable.
type Thresholds struct {
	// NotifyMin is the score at which a finding raises the bell and badges.
	NotifyMin int
	// BlockMin is the score at which a finding blocks a deploy (the gate itself is Phase 35's).
	BlockMin int
}

// DefaultThresholds are the global defaults of D-06: notify at High (7.0) and above, block at Critical (9.0).
func DefaultThresholds() Thresholds { return Thresholds{NotifyMin: FloorHigh, BlockMin: FloorCritical} }

// ValidThreshold reports whether t is a threshold: 1 to 100 tenths.
func ValidThreshold(t int) bool { return t >= MinThreshold && t <= MaxThreshold }

// The categories of an ignore (D-13): why the finding does not count.
const (
	CategoryNotAffected  = "not_affected"
	CategoryAcceptedRisk = "accepted_risk"
	CategoryMitigated    = "mitigated"
)

// ValidCategory reports whether c is one of the ignore categories.
func ValidCategory(c string) bool {
	switch c {
	case CategoryNotAffected, CategoryAcceptedRisk, CategoryMitigated:
		return true
	}
	return false
}

// The scopes an ignore reports (D-10): one environment, or every environment.
const (
	ScopeEnvironment = "environment"
	ScopeAll         = "all"
)

// Ignore is one ignore of a vulnerability (VPOL-03). Pkg "" is any package, Repository "" is every image and EnvID "" is
// every environment (D-09, D-10, D-14). A zero ExpiresAt never expires.
type Ignore struct {
	ID         string
	VulnID     string
	Pkg        string
	Repository string
	EnvID      string
	Category   string
	Reason     string
	ExpiresAt  time.Time
}

// Active reports whether the ignore applies at now. It does while it has no expiry or now is strictly before ExpiresAt; at
// ExpiresAt exactly it no longer does (D-12). Nothing here reads a clock.
func (i Ignore) Active(now time.Time) bool {
	return i.ExpiresAt.IsZero() || now.Before(i.ExpiresAt)
}

// Scope is ScopeAll for an ignore of every environment and ScopeEnvironment for one environment's.
func (i Ignore) Scope() string {
	if i.EnvID == "" {
		return ScopeAll
	}
	return ScopeEnvironment
}
