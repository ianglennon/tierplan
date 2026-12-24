// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package release

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"golang.org/x/mod/semver"
)

// BlockedRelease is a release newer than the running one that is not offered, and why: incomplete or
// unverified. The zero value is that there is none.
type BlockedRelease struct{ Version, Reason string }

// State is what the check knows, as the server tells it.
type State struct {
	// Running is the running version.
	Running string
	// Unavailable says why this build does not check (UnavailableNotRelease,
	// UnavailableOtherSource); empty when it does.
	Unavailable string
	// Offer is the verified release newer than Running, with its v; empty when there is none.
	Offer string
	// Blocked is the highest release above Offer, or above Running when there is none, that the last
	// round that did not fail would not offer (D-24).
	Blocked BlockedRelease
	// LastCheckAt is when the last round ended and LastOKAt when the last one that did not fail
	// did; zero when none has.
	LastCheckAt time.Time
	LastOKAt    time.Time
	// LastErrorCode is why the last round failed; empty when it did not.
	LastErrorCode string
	// Checking says that a round is running or about to.
	Checking bool
}

// State is what the check knows now. It reads the stored row on each call and keeps no copy, so
// what it says is the same after a restart. The offer and what is blocked are derived against the
// running version, so an offer that has been installed is gone without a request (D-16). A build that does not check says
// only that, whatever an earlier build left in the database: semver puts every version above one it
// cannot read, and an edge build sorts below the release it was built after. While the check is off
// nothing it found is told either, so that no client can show an old result as current (D-20); the
// row stays and is told again once the check is on.
func (s *Service) State(ctx context.Context) (State, error) {
	st := State{Running: s.build.Version, Unavailable: s.build.Unavailable}
	if !s.enabled() { // off, or a build that does not check
		return st, nil
	}
	// Asked before the row is read: a round stores its result before it stops being one that is
	// running, so whoever is told here that none runs reads what the last one found.
	s.mu.Lock()
	st.Checking = s.checking
	s.mu.Unlock()

	row, err := s.store.RQ.GetReleaseCheckState(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return st, nil // no round has ended
	}
	if err != nil {
		return State{}, fmt.Errorf("read the release check state: %w", err)
	}
	st.LastCheckAt, st.LastOKAt = timeOf(row.LastCheckAt), timeOf(row.LastOkAt)
	st.LastErrorCode = row.LastErrorCode
	// semver puts an empty version below every other.
	if semver.Compare(row.OfferedVersion, s.build.Version) > 0 {
		st.Offer = row.OfferedVersion
	}
	if semver.Compare(row.BlockedVersion, s.build.Version) > 0 {
		st.Blocked = BlockedRelease{Version: row.BlockedVersion, Reason: row.BlockedReason}
	}
	return st, nil
}

// timeOf is a stored time: UTC unix nanoseconds, 0 for never.
func timeOf(nanos int64) time.Time {
	if nanos == 0 {
		return time.Time{}
	}
	return time.Unix(0, nanos).UTC()
}
