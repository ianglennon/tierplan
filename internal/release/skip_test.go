// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package release

import (
	"testing"

	"github.com/ianglennon/tierplan/internal/store/sqlc"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// TestReleaseRule: what is offered, what is shown as skipped and what the bell tells, from the
// running version, the stored offer, the stored skip, the switch and the build (REL-04, D-30).
func TestReleaseRule(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, running, offered, skipped string
		off                             bool
		unavailable                     string
		// offer, skip and notice are the versions wanted, "" for none.
		offer, skip, notice string
	}{
		{name: "nothing stored"},
		{name: "offered above the running version", offered: "v0.6.0", offer: "v0.6.0", notice: "v0.6.0"},
		{name: "offered equal to the running version", offered: "v0.5.0"},
		{name: "offered below the running version", offered: "v0.4.0"},
		{name: "offered equal to the skipped one", offered: "v0.6.0", skipped: "v0.6.0", offer: "v0.6.0", skip: "v0.6.0"},
		{name: "a lower one than the skipped", offered: "v0.5.1", skipped: "v0.6.0", skip: "v0.6.0"},
		{name: "a lower minor than a skipped patch", offered: "v0.9.0", skipped: "v0.10.0", skip: "v0.10.0"},
		{name: "a higher one than the skipped", offered: "v0.6.1", skipped: "v0.6.0", offer: "v0.6.1", notice: "v0.6.1"},
		{name: "skipped equal to the running version", offered: "v0.6.0", skipped: "v0.5.0", offer: "v0.6.0", notice: "v0.6.0"},
		{name: "skipped below the running version", offered: "v0.6.0", skipped: "v0.4.0", offer: "v0.6.0", notice: "v0.6.0"},
		{name: "all three equal", offered: "v0.5.0", skipped: "v0.5.0"},
		{name: "offered and skipped below the running version", offered: "v0.4.0", skipped: "v0.4.0"},
		{name: "the offer withdrawn, its skip left behind", skipped: "v0.6.0"},
		{name: "only an installed offer left, a skip above", offered: "v0.5.0", skipped: "v0.6.0"},
		{name: "a pre-release of the skipped version runs", running: "v0.6.0-rc.1", offered: "v0.6.0", skipped: "v0.6.0", offer: "v0.6.0", skip: "v0.6.0"},
		{name: "the check is off", off: true, offered: "v0.6.0"},
		{name: "the check is off with a skip", off: true, offered: "v0.6.0", skipped: "v0.6.0"},
		{name: "not a release build", unavailable: UnavailableNotRelease, offered: "v0.6.0", skipped: "v0.6.0"},
		{name: "a build of another source", unavailable: UnavailableOtherSource, offered: "v0.6.0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			build := Build{Version: tc.running, Unavailable: tc.unavailable}
			if build.Version == "" {
				build.Version = "v0.5.0"
			}
			var skip Skip
			if tc.skipped != "" {
				skip = Skip{Version: tc.skipped, UserName: "admin"}
			}
			got := standingOf(build, !tc.off, tc.offered, skip)
			if got.offer != tc.offer || got.skip.Version != tc.skip || got.notice != tc.notice {
				t.Errorf("offer %q, skip %q, notice %q; want %q, %q, %q", got.offer, got.skip.Version, got.notice, tc.offer, tc.skip, tc.notice)
			}
			if tc.skip != "" && got.skip != skip {
				t.Errorf("the skip told of is %+v, want it whole: %+v", got.skip, skip)
			}
		})
	}
}

// TestReleaseSkipRowThatCannotBeRead: it passes over nothing and does not stand in the way of the
// state or the bell.
func TestReleaseSkipRowThatCannotBeRead(t *testing.T) {
	t.Parallel()
	r := newRoundRig(t, "v0.4.0")
	ctx := testsupport.Context(t)
	r.run(t)
	if err := r.store.Q.UpsertSetting(ctx, sqlc.UpsertSettingParams{Key: SettingSkip, Value: "not JSON"}); err != nil {
		t.Fatal(err)
	}
	st, err := r.State(ctx)
	if err != nil || st.Offer != "v0.4.0" || st.Skip.Version != "" {
		t.Errorf("state: offer %q, skip %+v, err %v; want v0.4.0 and no skip", st.Offer, st.Skip, err)
	}
	if notice, err := r.Notice(ctx); err != nil || notice != "v0.4.0" {
		t.Errorf("notice %q, err %v; want v0.4.0", notice, err)
	}

	// It names no other version than the one an undo asks for, so the undo removes it.
	tx, err := r.store.Write.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	was, removed, err := r.UnskipTx(ctx, tx, "v0.4.0")
	if err != nil || !removed || was != "" {
		t.Errorf("the undo: was %q, removed %v, err %v; want it removed with no version", was, removed, err)
	}
}
