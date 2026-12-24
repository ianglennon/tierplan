// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package release

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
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
	// Offer is the verified release newer than Running, with its v; empty when there is none, and
	// while a higher version than the one found is skipped.
	Offer string
	// Skip is the release an admin passed over, when it is the offered one or above it; its Version is
	// empty when there is none to tell of.
	Skip Skip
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
// running version, so an offer that has been installed is gone without a request (D-16), and with the
// skipped version by standingOf, so undoing a skip offers again without one. A build that does not check says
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
	st.Checking = s.checking()

	row, err := s.store.RQ.GetReleaseCheckState(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return st, nil // no round has ended
	}
	if err != nil {
		return State{}, fmt.Errorf("read the release check state: %w", err)
	}
	st.LastCheckAt, st.LastOKAt = timeOf(row.LastCheckAt), timeOf(row.LastOkAt)
	st.LastErrorCode = row.LastErrorCode
	skip, _, err := s.storedSkip(ctx, s.store.RQ)
	if err != nil {
		return State{}, err
	}
	stands := standingOf(s.build, true, row.OfferedVersion, skip)
	st.Offer, st.Skip = stands.offer, stands.skip
	// semver puts an empty version below every other.
	if semver.Compare(row.BlockedVersion, s.build.Version) > 0 {
		st.Blocked = BlockedRelease{Version: row.BlockedVersion, Reason: row.BlockedReason}
	}
	return st, nil
}

// Notice is the version an admin is told of without being asked, with its v; empty when there is
// none: nothing newer, the offered release skipped, the check off or a build that does not check. It
// reads two stored rows and starts no request.
func (s *Service) Notice(ctx context.Context) (string, error) {
	if !s.enabled() {
		return "", nil
	}
	row, err := s.store.RQ.GetReleaseCheckState(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read the release check state: %w", err)
	}
	skip, _, err := s.storedSkip(ctx, s.store.RQ)
	if err != nil {
		return "", err
	}
	return standingOf(s.build, true, row.OfferedVersion, skip).notice, nil
}

// ReleaseNotes are what is kept of the notes of one release.
type ReleaseNotes struct {
	// Version is the release, with its v.
	Version string
	// Body is Markdown as the project wrote it on GitHub, and Truncated says that it was cut at the
	// size cap.
	Body      string
	Truncated bool
	// Missing says that the notes were not had, which is not the same as a release with empty ones.
	Missing bool
}

// Notes are the notes of the releases between the running version and the offer.
type Notes struct {
	// Releases are the newest ten of them at most, the offered one first.
	Releases []ReleaseNotes
	// OlderOmitted says that there are more, older than those (D-27).
	OlderOmitted bool
}

// Notes are the stored notes of the releases above the running version up to the offered one, newest
// first. It makes no request. There are none without an offer, and so none while the check is off, on
// a build that does not check, once the offered release is the running one and while a higher version
// than the one found is skipped. The skipped release that is on offer has its notes as any other.
func (s *Service) Notes(ctx context.Context) (Notes, error) {
	st, err := s.State(ctx)
	if err != nil || st.Offer == "" {
		return Notes{}, err
	}
	rows, err := s.store.RQ.ListReleaseVersions(ctx)
	if err != nil {
		return Notes{}, fmt.Errorf("list the stored releases: %w", err)
	}
	var versions []string
	for _, row := range rows {
		if semver.Compare(row.Version, st.Running) > 0 && semver.Compare(row.Version, st.Offer) <= 0 {
			versions = append(versions, row.Version)
		}
	}
	slices.SortFunc(versions, func(a, b string) int { return semver.Compare(b, a) })
	out := Notes{OlderOmitted: len(versions) > maxNotes}
	for _, version := range versions[:min(len(versions), maxNotes)] {
		row, err := s.store.RQ.GetReleaseVersion(ctx, version)
		if err != nil {
			return Notes{}, fmt.Errorf("read the stored release %s: %w", version, err)
		}
		out.Releases = append(out.Releases, ReleaseNotes{
			Version: version, Body: row.Notes, Truncated: row.NotesTruncated != 0, Missing: row.NotesFetchedAt == 0,
		})
	}
	return out, nil
}

// lastCheck is when a round last ended that was not cancelled: the stored time of it, or the one kept
// in memory when that is later, as after a round whose result could not be stored. It is zero when
// there is none. A time after now counts as none, the clock having been set back.
func (s *Service) lastCheck(ctx context.Context, now time.Time) time.Time {
	var stored time.Time
	switch row, err := s.store.RQ.GetReleaseCheckState(ctx); {
	case err == nil:
		stored = timeOf(row.LastCheckAt)
	case !errors.Is(err, sql.ErrNoRows) && ctx.Err() == nil:
		s.log.Warn("release check: the time of the last check was not read", "error", err)
	}
	s.mu.Lock()
	attempted := s.attemptedAt
	s.mu.Unlock()

	var last time.Time
	for _, t := range []time.Time{stored, attempted} {
		if t.After(last) && !t.After(now) {
			last = t
		}
	}
	return last
}

// timeOf is a stored time: UTC unix nanoseconds, 0 for never.
func timeOf(nanos int64) time.Time {
	if nanos == 0 {
		return time.Time{}
	}
	return time.Unix(0, nanos).UTC()
}
