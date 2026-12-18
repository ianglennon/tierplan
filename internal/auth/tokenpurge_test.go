// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package auth_test

import (
	"context"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/auth"
)

const purgeDay = 24 * time.Hour

// TestPurgeAPITokens: the tracer case, a token revoked 91 days ago goes with its environment row (D-11).
func TestPurgeAPITokens(t *testing.T) {
	f := newLoginFixture(t)
	f.addUser(t, "admin")
	f.addToken(t, "tok-dead", "id-admin", auth.PrefixPersonal, time.Time{})
	if _, err := f.st.Write.Exec(`UPDATE api_tokens SET revoked_at = ? WHERE id = 'tok-dead'`,
		f.clk.now().Add(-91*purgeDay).UnixNano()); err != nil {
		t.Fatal(err)
	}
	n, err := auth.PurgeAPITokens(context.Background(), f.st, f.clk.now())
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("removed %d token rows, want 1", n)
	}
}
