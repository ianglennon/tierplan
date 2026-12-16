// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package access_test

import (
	"errors"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/access"
	"github.com/ianglennon/tierplan/internal/auth"
	"github.com/ianglennon/tierplan/internal/httpx"
)

// Token rotation (Phase 41, plan 41-11, TOK-05, D-09 to D-11).

// bearerAt authenticates secret through a bearer that reads the fixture clock.
func (f *ownedFixture) bearerAt(secret string) error {
	req := httptest.NewRequest("GET", "/api/fleet/summary", nil)
	_, err := auth.NewBearer(f.st, auth.BearerOptions{Now: f.clk.now, Enabled: func() bool { return true }}).Authenticate(req, secret)
	return err
}

func TestRotateToken(t *testing.T) {
	t.Run("both secrets until the overlap ends", func(t *testing.T) {
		f := newOwnedFixture(t)
		f.addUser(t, "alice")
		info, oldSecret, err := f.svc.CreateToken(f.ctx, testAdmin, "alice", access.CreateTokenInput{Name: "ci"})
		if err != nil {
			t.Fatal(err)
		}
		exp := testNow.Add(90 * 24 * time.Hour)
		rotated, newSecret, err := f.svc.RotateToken(f.ctx, testAdmin, "alice", info.ID, access.RotateTokenInput{ExpiresAt: &exp})
		if err != nil {
			t.Fatal(err)
		}
		if rotated.ID != info.ID || newSecret == oldSecret {
			t.Fatalf("rotated id %q, secrets equal %v; want the same token with a new secret", rotated.ID, newSecret == oldSecret)
		}
		for name, secret := range map[string]string{"old": oldSecret, "new": newSecret} {
			if err := f.bearerAt(secret); err != nil {
				t.Fatalf("%s secret inside the overlap: %v", name, err)
			}
		}

		var prevUntil int64
		if err := f.st.Read.QueryRow(`SELECT prev_expires_at FROM api_tokens WHERE id = ?`, info.ID).Scan(&prevUntil); err != nil {
			t.Fatal(err)
		}
		if want := testNow.Add(access.TokenRotationOverlap).UnixNano(); prevUntil != want {
			t.Fatalf("prev_expires_at = %d, want now + 1h (%d)", prevUntil, want)
		}
		f.clk.t = time.Unix(0, prevUntil).UTC() // the window is half-open: the overlap is over at this instant
		var ref *httpx.AuthRefusal
		if err := f.bearerAt(oldSecret); !errors.As(err, &ref) || ref.Reason != auth.ReasonTokenRotated {
			t.Fatalf("old secret at the end of the overlap: %v, want a rotated refusal", err)
		}
		if err := f.bearerAt(newSecret); err != nil {
			t.Fatalf("new secret after the overlap: %v", err)
		}
	})
}
