// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package release

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"golang.org/x/mod/semver"

	"github.com/ianglennon/tierplan/internal/store/sqlc"
)

// SettingSkip is the settings row of the release an admin passed over: one for the whole install
// (D-29). It is a choice of a person and not something found, so it is in a backup like the other
// settings (D-31).
const SettingSkip = "release_skip"

// Skip is one version that was passed over, and who did it and when. The zero value is that there is
// none. The name is the one the user had then, as in the audit log, so that a deleted user still has
// one.
type Skip struct {
	Version  string    `json:"version"`
	UserID   string    `json:"userId"`
	UserName string    `json:"userName"`
	At       time.Time `json:"at"`
}

// standing is what the rule makes of the stored offer and the stored skip for the running version.
type standing struct {
	// offer is the release on offer, a skipped one included; empty when there is none.
	offer string
	// skip is the skip to tell of; its Version is empty when there is none.
	skip Skip
	// notice is the version to tell an admin of without being asked; empty when there is none.
	notice string
}

// standingOf is the one rule of offer, skip and notice, which State, Notes, Notice and SkipTx all
// follow, so that About and the bell cannot say different things. offered is the stored offer. It is
// none once the running version has reached it, and none is told while the check is off or on a build
// that does not check. While a higher version is skipped no lower one is offered in its place, also
// when the skipped one was withdrawn or no longer verifies (D-30). The skipped version itself stays
// on offer and is no notice; a higher one is offered and told of again.
func standingOf(build Build, enabled bool, offered string, skip Skip) standing {
	var st standing
	// semver puts an empty version below every other: with nothing skipped every offer is above it.
	if !enabled || build.Unavailable != "" || semver.Compare(offered, build.Version) <= 0 {
		return st
	}
	if semver.Compare(skip.Version, build.Version) > 0 && semver.Compare(skip.Version, offered) >= 0 {
		st.skip = skip
	}
	if semver.Compare(offered, skip.Version) >= 0 {
		st.offer = offered
	}
	if semver.Compare(offered, skip.Version) > 0 {
		st.notice = offered
	}
	return st
}

// ForgetInstalledSkip removes the skip once the running version is the skipped one or above it, so
// that going back to an older TierPlan later tells of the release again (D-30). The server calls it at
// start. It writes no audit entry, since nobody chose it. A build that does not check leaves the row:
// it has no version to compare.
func (s *Service) ForgetInstalledSkip(ctx context.Context) error {
	if !s.Checks() {
		return nil
	}
	skip, _, err := s.storedSkip(ctx, s.store.RQ)
	if err != nil || !semver.IsValid(skip.Version) || semver.Compare(s.build.Version, skip.Version) < 0 {
		return err
	}
	if err := s.store.Q.DeleteSetting(ctx, SettingSkip); err != nil {
		return fmt.Errorf("delete %s: %w", SettingSkip, err)
	}
	s.log.Info("release check: the skip is removed, the skipped version or a higher one runs", "skipped", skip.Version, "running", s.build.Version)
	return nil
}

// ErrNotOffered is what SkipTx answers for a version that is not the offered one.
var ErrNotOffered = errors.New("that version is not the one on offer")

// SkipTx passes over version inside the caller's write transaction, which audits it too. changed is
// false when it is the skipped one already: the first person and time stay. version has to be the
// offered one as it stands in this transaction, so that a page that is out of date passes over
// nothing its reader has not seen (D-30). It answers ErrUnavailable in a build that does not check
// and ErrOff while the check is off.
func (s *Service) SkipTx(ctx context.Context, tx *sql.Tx, version, userID, userName string) (changed bool, err error) {
	if !s.Checks() {
		return false, ErrUnavailable
	}
	if !s.enabled() {
		return false, ErrOff
	}
	q := s.store.Q.WithTx(tx)
	held, _, err := s.storedSkip(ctx, q)
	if err != nil || held.Version == version {
		return false, err
	}
	row, err := q.GetReleaseCheckState(ctx)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, fmt.Errorf("read the release check state: %w", err)
	}
	// With no row the offer is empty, and so is what is on offer.
	if standingOf(s.build, true, row.OfferedVersion, held).offer != version {
		return false, ErrNotOffered
	}
	now := s.clock.Now().UTC()
	value, err := json.Marshal(Skip{Version: version, UserID: userID, UserName: userName, At: now})
	if err != nil {
		return false, fmt.Errorf("encode the skip: %w", err)
	}
	if err := q.UpsertSetting(ctx, sqlc.UpsertSettingParams{Key: SettingSkip, Value: string(value), UpdatedAt: now.UnixNano()}); err != nil {
		return false, fmt.Errorf("store %s: %w", SettingSkip, err)
	}
	return true, nil
}

// ErrNotSkipped is what UnskipTx answers for a version that is not the skipped one while another is.
var ErrNotSkipped = errors.New("another version is the skipped one")

// UnskipTx takes the skip of version back inside the caller's write transaction. When the skip held in
// this transaction is of another version it changes nothing and answers ErrNotSkipped, so that a page
// that is out of date takes back nothing its reader has not seen (D-30). removed is false when nothing
// was skipped, and was is what was, empty when the row could not be read: such a row names no other
// version, and is removed. It is allowed while the check is off too: it only takes a choice back and
// tells of nothing that was found.
func (s *Service) UnskipTx(ctx context.Context, tx *sql.Tx, version string) (was string, removed bool, err error) {
	q := s.store.Q.WithTx(tx)
	held, found, err := s.storedSkip(ctx, q)
	if err != nil || !found {
		return "", false, err
	}
	if held.Version != "" && held.Version != version {
		return "", false, ErrNotSkipped
	}
	if err := q.DeleteSetting(ctx, SettingSkip); err != nil {
		return "", false, fmt.Errorf("delete %s: %w", SettingSkip, err)
	}
	return held.Version, true, nil
}

// storedSkip is the skip that q reads, and whether there is a row of one. A row that cannot be read
// counts as no version passed over, so that it does not stand in the way of the state; a new skip
// writes over it and an undo removes it.
func (s *Service) storedSkip(ctx context.Context, q *sqlc.Queries) (skip Skip, found bool, err error) {
	value, err := q.GetSetting(ctx, SettingSkip)
	if errors.Is(err, sql.ErrNoRows) {
		return Skip{}, false, nil
	}
	if err != nil {
		return Skip{}, false, fmt.Errorf("read %s: %w", SettingSkip, err)
	}
	if err := json.Unmarshal([]byte(value), &skip); err != nil {
		s.log.Warn("release check: the stored skip cannot be read", "error", err)
		return Skip{}, true, nil
	}
	return skip, true, nil
}
