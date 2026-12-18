// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package access_test

import (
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
