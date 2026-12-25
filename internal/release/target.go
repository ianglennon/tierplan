// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package release

import "context"

// NoTarget says why there is no release to move to.
type NoTarget string

// The reasons, a closed list.
const (
	NoTargetUpToDate       NoTarget = "up_to_date"
	NoTargetNoneOffered    NoTarget = "none_offered"
	NoTargetCheckOff       NoTarget = "check_off"
	NoTargetNotRelease     NoTarget = UnavailableNotRelease
	NoTargetOtherSource    NoTarget = UnavailableOtherSource
	NoTargetNeverChecked   NoTarget = "never_checked"
	NoTargetNeverSucceeded NoTarget = "never_succeeded"
)

// Target is the release to move to, or the one reason there is none.
type Target struct {
	Version  string
	Digest   string
	Verified bool
	Skipped  bool
	None     NoTarget
}

// Image is not written yet.
func (t Target) Image() string { return "" }

// Pinned is not written yet.
func (t Target) Pinned() string { return "" }

// Target is not written yet.
func (s *Service) Target(context.Context) (Target, error) { return Target{}, nil }
