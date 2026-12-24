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

func standingOf(Build, bool, string, Skip) standing { return standing{} }

// Notice is the version the bell tells of.
func (s *Service) Notice(context.Context) (string, error) { return "", nil }

// ForgetInstalledSkip removes a skip that is over.
func (s *Service) ForgetInstalledSkip(context.Context) error { return nil }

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
	// With no row the offer is empty.
	if row.OfferedVersion != version || semver.Compare(version, s.build.Version) <= 0 {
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

// UnskipTx takes the skip back inside the caller's write transaction. removed is false when nothing
// was skipped, and version is what was, empty when the row could not be read. It is allowed while
// the check is off too: it only takes a choice back and tells of nothing that was found.
func (s *Service) UnskipTx(ctx context.Context, tx *sql.Tx) (version string, removed bool, err error) {
	q := s.store.Q.WithTx(tx)
	held, found, err := s.storedSkip(ctx, q)
	if err != nil || !found {
		return "", false, err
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
