// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server_test

import (
	"bytes"
	"crypto/rand"
	"net/http"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/auth"
	"github.com/ianglennon/tierplan/internal/server/servertest"
)

// TestBearerRotation: a rotated token's previous secret works for its overlap and
// not a nanosecond longer, always under the token's own state (D-09, D-13).
func TestBearerRotation(t *testing.T) {
	const path = "/api/me"

	t.Run("overlap then stop", func(t *testing.T) {
		s := newBearerServer(t, nil, nil)
		old, id := s.mint(servertest.ArchetypeViewerA, "rotate-overlap", nil)
		until := s.clk.now().Add(time.Hour)
		fresh := s.rotateRow(id, &until)

		for name, tok := range map[string]string{"old": old, "new": fresh} {
			if rec := s.call(bearerCall{Path: path, Token: tok}); rec.Code != http.StatusOK {
				t.Fatalf("%s secret during the overlap: status = %d, want 200; body %s", name, rec.Code, rec.Body)
			}
		}

		s.clk.advance(time.Hour)
		unknown, err := auth.NewToken(auth.PrefixPersonal, rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		want := s.call(bearerCall{Path: path, Token: unknown})
		got := s.call(bearerCall{Path: path, Token: old})
		if got.Code != http.StatusUnauthorized || got.Header().Get("WWW-Authenticate") != wantChallenge {
			t.Fatalf("old secret at prev_expires_at: status = %d, want 401; body %s", got.Code, got.Body)
		}
		if !bytes.Equal(got.Body.Bytes(), want.Body.Bytes()) {
			t.Fatalf("the rotated 401 differs from an unknown token's:\n got %s\nwant %s", got.Body, want.Body)
		}
		if rec := s.call(bearerCall{Path: path, Token: fresh}); rec.Code != http.StatusOK {
			t.Fatalf("new secret after the overlap: status = %d, want 200; body %s", rec.Code, rec.Body)
		}
	})
}
