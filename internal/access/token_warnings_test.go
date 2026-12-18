// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package access_test

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/access"
)

// Token expiry warnings (plan 44-07, TADM-04, D-13 to D-18, AM-04 to AM-06).

const day = 24 * time.Hour

// warningTokenIDs is the token IDs of the warnings in order.
func warningTokenIDs(ws []access.TokenWarning) []string {
	ids := make([]string, 0, len(ws))
	for _, w := range ws {
		ids = append(ids, w.TokenID)
	}
	return ids
}

func TestTokenWarningsOwners(t *testing.T) {
	t.Run("a token with 6 days left", func(t *testing.T) {
		f := newOwnedFixture(t)
		f.addUser(t, "alice")
		exp := testNow.Add(90 * day)
		info := f.mkAdminToken(t, "alice", "ci", &exp)

		f.clk.t = testNow.Add(84 * day)
		got, err := f.svc.TokenWarnings(f.ctx, "alice", false)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 1 {
			t.Fatalf("warnings = %+v, want one", got)
		}
		w := got[0]
		if w.TokenID != info.ID || w.Name != "ci" || w.Threshold != 7 || !w.ExpiresAt.Equal(exp) ||
			w.OwnerID != "alice" || w.OwnerKind != access.KindUser {
			t.Fatalf("warning = %+v, want ci at threshold 7 expiring %v for alice of kind user", w, exp)
		}

		if err := f.svc.RevokeToken(f.ctx, testAdmin, "alice", info.ID); err != nil {
			t.Fatal(err)
		}
		got, err = f.svc.TokenWarnings(f.ctx, "alice", false)
		if err != nil {
			t.Fatal(err)
		}
		if got == nil || len(got) != 0 {
			t.Fatalf("warnings after a revoke = %#v, want an empty non-nil slice", got)
		}
	})
}

// sameWarnings fails unless got is exactly the want token IDs, in that order. Whole lists are compared, so
// one extra item fails.
func sameWarnings(t *testing.T, label string, got []access.TokenWarning, want ...string) {
	t.Helper()
	if want == nil {
		want = []string{}
	}
	if g := warningTokenIDs(got); !slices.Equal(g, want) {
		t.Fatalf("%s: warnings %v, want %v", label, g, want)
	}
}

// warnings reads the caller's warnings at the fixture clock.
func (f *ownedFixture) warnings(t *testing.T, caller string, includeService bool) []access.TokenWarning {
	t.Helper()
	got, err := f.svc.TokenWarnings(f.ctx, caller, includeService)
	if err != nil {
		t.Fatal(err)
	}
	if got == nil {
		t.Fatal("TokenWarnings returned a nil slice")
	}
	return got
}

// thresholdOf is the threshold of the warning of token id, or -1 when there is none.
func thresholdOf(ws []access.TokenWarning, id string) int {
	for _, w := range ws {
		if w.TokenID == id {
			return w.Threshold
		}
	}
	return -1
}

// TestTokenWarningsStagesThroughTheService runs the boundaries of the rule through the query, so its bounds
// are no tighter than the rule: a 90-day token at each distance from its expiry.
func TestTokenWarningsStagesThroughTheService(t *testing.T) {
	f := newOwnedFixture(t)
	f.addUser(t, "alice")
	exp := testNow.Add(90 * day)
	info := f.mkAdminToken(t, "alice", "ci", &exp)
	for _, c := range []struct {
		name      string
		remaining time.Duration
		want      int
	}{
		{"14 days plus 1 ns", 14*day + 1, -1},
		{"exactly 14 days", 14 * day, 14},
		{"7 days plus 1 ns", 7*day + 1, 14},
		{"exactly 7 days", 7 * day, 7},
		{"1 day plus 1 ns", day + 1, 7},
		{"exactly 1 day", day, 1},
		{"1 ns", 1, 1},
		{"the expiry instant", 0, 0},
		{"7 days minus 1 ns after it", -(7*day - 1), 0},
		{"exactly 7 days after it", -7 * day, -1},
		{"30 days after it", -30 * day, -1},
	} {
		f.clk.t = exp.Add(-c.remaining)
		if got := thresholdOf(f.warnings(t, "alice", false), info.ID); got != c.want {
			t.Errorf("%s: threshold %d, want %d", c.name, got, c.want)
		}
	}
}

// TestTokenWarningsLifeThroughTheService is the life rule (D-15, AM-05) through the query.
func TestTokenWarningsLifeThroughTheService(t *testing.T) {
	f := newOwnedFixture(t)
	f.addUser(t, "alice")
	mk := func(name string, life time.Duration) string {
		exp := testNow.Add(life)
		return f.mkAdminToken(t, "alice", name, &exp).ID
	}
	life14, life10, life3, life1, life1ns := mk("life14", 14*day), mk("life10", 10*day), mk("life3", 3*day), mk("life1", day), mk("life1ns", day+1)
	for _, c := range []struct {
		name string
		at   time.Duration // from the creation of every token
		id   string
		want int
	}{
		{"14-day life, 14 days left", 0, life14, -1},
		{"14-day life, 7 days left", 7 * day, life14, 7},
		{"10-day life, 9 days left", day, life10, -1},
		{"3-day life, 2 days left", day, life3, -1},
		{"3-day life, 1 day left", 2 * day, life3, 1},
		{"1-day life, at creation", 0, life1, -1},
		{"1-day life, 1 ns left", day - 1, life1, -1},
		{"1-day life, at its expiry", day, life1, -1},
		{"1-day life, after its expiry", day + day/2, life1, -1},
		{"1-day-plus-1ns life, 1 day left", 1, life1ns, 1},
		{"1-day-plus-1ns life, at its expiry", day + 1, life1ns, 0},
	} {
		f.clk.t = testNow.Add(c.at)
		if got := thresholdOf(f.warnings(t, "alice", false), c.id); got != c.want {
			t.Errorf("%s: threshold %d, want %d", c.name, got, c.want)
		}
	}
}

func TestTokenWarningsRotation(t *testing.T) {
	// A rotation keeps created_at (AM-04), so the life of a rotated token runs from its first creation.
	rotateTo := func(t *testing.T, f *ownedFixture, id string, in access.RotateTokenInput) {
		t.Helper()
		if _, _, err := f.svc.RotateToken(f.ctx, testAdmin, "alice", id, in); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("AM-04 a token made 200 days ago and rotated to expire in 3 days warns at once", func(t *testing.T) {
		f := newOwnedFixture(t)
		f.addUser(t, "alice")
		exp := testNow.Add(300 * day)
		info := f.mkAdminToken(t, "alice", "old", &exp)
		f.clk.t = testNow.Add(200 * day)
		sameWarnings(t, "before the rotation", f.warnings(t, "alice", false))
		next := f.clk.t.Add(3 * day)
		rotateTo(t, f, info.ID, access.RotateTokenInput{ExpiresAt: &next})
		got := f.warnings(t, "alice", false)
		sameWarnings(t, "after the rotation", got, info.ID)
		if got[0].Threshold != 7 || !got[0].ExpiresAt.Equal(next) {
			t.Fatalf("warning = %+v, want threshold 7 expiring %v", got[0], next)
		}
	})
	t.Run("a token rotated from 5 days left to 90 days gives none", func(t *testing.T) {
		f := newOwnedFixture(t)
		f.addUser(t, "alice")
		exp := testNow.Add(30 * day)
		info := f.mkAdminToken(t, "alice", "ci", &exp)
		f.clk.t = exp.Add(-5 * day)
		sameWarnings(t, "before the rotation", f.warnings(t, "alice", false), info.ID)
		next := f.clk.t.Add(90 * day)
		rotateTo(t, f, info.ID, access.RotateTokenInput{ExpiresAt: &next})
		sameWarnings(t, "after the rotation", f.warnings(t, "alice", false))
	})
	t.Run("AM-06 a rotation that keeps an expiry inside a threshold keeps the warning, on purpose", func(t *testing.T) {
		// The warning is true: the token still ends at the same time. A rotation clears a warning only by
		// moving the expiry, so this is intended and nobody should repair it.
		f := newOwnedFixture(t)
		f.addUser(t, "alice")
		exp := testNow.Add(30 * day)
		info := f.mkAdminToken(t, "alice", "ci", &exp)
		f.clk.t = exp.Add(-6 * day)
		before := f.warnings(t, "alice", false)
		sameWarnings(t, "before", before, info.ID)
		rotateTo(t, f, info.ID, access.RotateTokenInput{KeepExpiry: true})
		after := f.warnings(t, "alice", false)
		sameWarnings(t, "after keeping the expiry", after, info.ID)
		if after[0].Threshold != before[0].Threshold || !after[0].ExpiresAt.Equal(before[0].ExpiresAt) {
			t.Fatalf("after = %+v, want the same item as %+v", after[0], before[0])
		}
		// Naming the same expiry outright is the same thing.
		rotateTo(t, f, info.ID, access.RotateTokenInput{ExpiresAt: &exp})
		sameWarnings(t, "after naming the same expiry", f.warnings(t, "alice", false), info.ID)
	})
	t.Run("an expired token that is rotated gives none", func(t *testing.T) {
		f := newOwnedFixture(t)
		f.addUser(t, "alice")
		exp := testNow.Add(90 * day)
		info := f.mkAdminToken(t, "alice", "ci", &exp)
		f.clk.t = exp.Add(day)
		sameWarnings(t, "expired", f.warnings(t, "alice", false), info.ID)
		next := f.clk.t.Add(90 * day)
		rotateTo(t, f, info.ID, access.RotateTokenInput{ExpiresAt: &next})
		sameWarnings(t, "after the rotation", f.warnings(t, "alice", false))
	})
}

func TestTokenWarningsOwnersAndOrder(t *testing.T) {
	t.Run("a revoked token, no expiry, a disabled owner and a deleted owner give none", func(t *testing.T) {
		f := newOwnedFixture(t)
		for _, u := range []string{"alice", "dora", "dan"} {
			f.addUser(t, u)
		}
		exp := testNow.Add(90 * day)
		revoked := f.mkAdminToken(t, "alice", "revoked", &exp)
		f.mkAdminToken(t, "alice", "forever", nil)
		live := f.mkAdminToken(t, "alice", "live", &exp)
		disabled := f.mkAdminToken(t, "dora", "disabled", &exp)
		f.mkAdminToken(t, "dan", "deleted", &exp)
		if err := f.svc.RevokeToken(f.ctx, testAdmin, "alice", revoked.ID); err != nil {
			t.Fatal(err)
		}
		f.setUser(t, "dora", "disabled = 1")
		f.setUser(t, "dan", fmt.Sprintf("deleted_at = %d", testNow.UnixNano()))
		f.clk.t = exp.Add(-5 * day)

		sameWarnings(t, "alice", f.warnings(t, "alice", false), live.ID)
		sameWarnings(t, "a disabled owner", f.warnings(t, "dora", false))
		sameWarnings(t, "a deleted owner", f.warnings(t, "dan", false))

		f.setUser(t, "dora", "disabled = 0")
		sameWarnings(t, "the owner enabled again", f.warnings(t, "dora", false), disabled.ID)
	})

	t.Run("a person's and every service account's tokens, and nobody else's", func(t *testing.T) {
		f := newOwnedFixture(t)
		f.addUser(t, "alice")
		f.addUser(t, "bob")
		f.addServiceAccount(t, "sa-1")
		f.addServiceAccount(t, "sa-2")
		at := func(days time.Duration) *time.Time { v := testNow.Add(days * day); return &v }
		ta := f.mkAdminToken(t, "alice", "a", at(90))
		tb := f.mkAdminToken(t, "bob", "b", at(89))
		t1 := f.mkAdminToken(t, "sa-1", "s1", at(91), access.ForServiceAccount())
		t2 := f.mkAdminToken(t, "sa-2", "s2", at(88), access.ForServiceAccount())
		f.clk.t = testNow.Add(85 * day)

		sameWarnings(t, "alice without service accounts", f.warnings(t, "alice", false), ta.ID)
		got := f.warnings(t, "alice", true)
		sameWarnings(t, "alice with service accounts", got, t2.ID, ta.ID, t1.ID)
		kinds := make([]string, 0, len(got))
		for _, w := range got {
			kinds = append(kinds, w.OwnerKind)
		}
		if !slices.Equal(kinds, []string{access.KindService, access.KindUser, access.KindService}) {
			t.Fatalf("owner kinds = %v", kinds)
		}
		if got[0].OwnerID != "sa-2" || got[0].OwnerName != "sa-2" {
			t.Fatalf("owner of the first = %q %q, want sa-2", got[0].OwnerID, got[0].OwnerName)
		}
		sameWarnings(t, "bob without service accounts", f.warnings(t, "bob", false), tb.ID)
		sameWarnings(t, "bob with service accounts", f.warnings(t, "bob", true), t2.ID, tb.ID, t1.ID)
		sameWarnings(t, "a person with no tokens", f.warnings(t, "nobody", true), t2.ID, t1.ID)
	})

	t.Run("two tokens of one owner at different stages give two items and one token one", func(t *testing.T) {
		f := newOwnedFixture(t)
		f.addUser(t, "alice")
		e1, e2, e3 := testNow.Add(90*day), testNow.Add(91*day), testNow.Add(92*day)
		first := f.mkAdminToken(t, "alice", "first", &e1)
		second := f.mkAdminToken(t, "alice", "second", &e2)
		third := f.mkAdminToken(t, "alice", "third", &e3)
		f.clk.t = e1.Add(-12 * time.Hour) // first: 1 day left; second: 1.5 days; third: 2.5 days
		got := f.warnings(t, "alice", false)
		sameWarnings(t, "stages", got, first.ID, second.ID, third.ID)
		if got[0].Threshold != 1 || got[1].Threshold != 7 || got[2].Threshold != 7 {
			t.Fatalf("thresholds = %d %d %d, want 1 7 7", got[0].Threshold, got[1].Threshold, got[2].Threshold)
		}
		f.clk.t = e1.Add(12 * time.Hour) // first expired 12 hours ago; second has 12 hours left; third 1.5 days
		got = f.warnings(t, "alice", false)
		sameWarnings(t, "later", got, first.ID, second.ID, third.ID)
		if got[0].Threshold != 0 || got[1].Threshold != 1 || got[2].Threshold != 7 {
			t.Fatalf("thresholds = %d %d %d, want 0 1 7", got[0].Threshold, got[1].Threshold, got[2].Threshold)
		}
	})

	t.Run("the nearest expiry comes first and equal ones go by ID", func(t *testing.T) {
		f := newOwnedFixture(t)
		f.addUser(t, "alice")
		same, later := testNow.Add(90*day), testNow.Add(91*day)
		a := f.mkAdminToken(t, "alice", "a", &later)
		b := f.mkAdminToken(t, "alice", "b", &same)
		c := f.mkAdminToken(t, "alice", "c", &same)
		d := f.mkAdminToken(t, "alice", "d", &same)
		f.clk.t = same.Add(-2 * day)
		tied := []string{b.ID, c.ID, d.ID}
		slices.Sort(tied)
		sameWarnings(t, "order", f.warnings(t, "alice", false), append(tied, a.ID)...)
	})
}
