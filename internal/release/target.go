// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package release

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/ianglennon/tierplan/internal/agents"
)

// NoTarget says why there is no release to move to.
type NoTarget string

// The reasons, a closed list. A caller is told exactly one of them.
const (
	// NoTargetUpToDate is that the last round did not fail and found nothing newer.
	NoTargetUpToDate NoTarget = "up_to_date"
	// NoTargetNoneOffered is that a newer version may be there and is not offered: one is held back,
	// a higher one than the found one is skipped or the last round failed.
	NoTargetNoneOffered NoTarget = "none_offered"
	// NoTargetCheckOff is that the check is turned off.
	NoTargetCheckOff NoTarget = "check_off"
	// NoTargetNotRelease and NoTargetOtherSource are a build that does not check for releases.
	NoTargetNotRelease  NoTarget = UnavailableNotRelease
	NoTargetOtherSource NoTarget = UnavailableOtherSource
	// NoTargetNeverChecked is that no round has ended, also while the first one runs.
	NoTargetNeverChecked NoTarget = "never_checked"
	// NoTargetNeverSucceeded is that rounds have ended and every one of them failed.
	NoTargetNeverSucceeded NoTarget = "never_succeeded"
)

// Target is the release to move to, or the one reason there is none.
type Target struct {
	// Version is the offered release, with its v; empty when there is none.
	Version string
	// Digest is the index digest of the server image as it is stored for Version; empty when none
	// is stored.
	Digest string
	// Verified says that the stored release is verified and has the digests of all four images.
	Verified bool
	// Skipped says that an admin passed Version over. It stays the release to move to.
	Skipped bool
	// None says why there is no release to move to; empty when there is one.
	None NoTarget
}

// Image is the server image of the release to move to, pinned to its verified digest, in the one
// form an admin is told to run (D-10): the repository, the tag without the v and the digest. It is
// empty unless Verified, so that no command can be built from a digest that was not verified.
func (t Target) Image() string {
	tag, ok := agents.ReleaseTag(t.Version)
	if !t.Verified || !ok {
		return ""
	}
	return ServerRepository + ":" + tag + "@" + t.Digest
}

// Pinned is the server repository with the stored digest, whether or not it is Verified; empty when
// no digest is stored. It is only for looking up what an engine already holds, and is never shown to
// a person: what a person is told to run is Image.
func (t Target) Pinned() string {
	if t.Digest == "" {
		return ""
	}
	return ServerRepository + "@" + t.Digest
}

// Target is the release to move to, or why there is none. What is offered and what is skipped is
// what State says, so that it cannot differ from TierPlan updates. The release is not verified again
// here, which would contact the network: what a round stored is read, and no request is made.
func (s *Service) Target(ctx context.Context) (Target, error) {
	st, err := s.State(ctx)
	if err != nil {
		return Target{}, err
	}
	if st.Offer == "" {
		return Target{None: s.noTarget(st)}, nil
	}
	// State tells of a skip with an offer only when it is the offered version that was skipped.
	t := Target{Version: st.Offer, Skipped: st.Skip.Version != ""}
	row, err := s.store.RQ.GetReleaseVersion(ctx, st.Offer)
	if errors.Is(err, sql.ErrNoRows) {
		return t, nil
	}
	if err != nil {
		return Target{}, fmt.Errorf("read the stored release %s: %w", st.Offer, err)
	}
	t.Digest = row.ServerDigest
	t.Verified = row.Status == statusVerified && row.ServerDigest != "" && row.AgentDigest != "" &&
		row.IngressDigest != "" && row.KeepalivedDigest != ""
	return t, nil
}

// noTarget is why st offers nothing. The order is that of the rows of TierPlan updates on the page:
// up to date is said only where none of the other reasons holds.
func (s *Service) noTarget(st State) NoTarget {
	switch {
	case st.Unavailable != "":
		return NoTarget(st.Unavailable)
	case !s.enabled(): // State says nothing more than for a check that has not run.
		return NoTargetCheckOff
	case st.LastCheckAt.IsZero():
		return NoTargetNeverChecked
	case st.LastOKAt.IsZero():
		return NoTargetNeverSucceeded
	case st.Blocked.Version != "" || st.LastErrorCode != "" || st.Skip.Version != "":
		return NoTargetNoneOffered
	}
	return NoTargetUpToDate
}
