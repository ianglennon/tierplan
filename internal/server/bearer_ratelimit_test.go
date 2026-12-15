// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server_test

import (
	"crypto/rand"
	"net/http"
	"testing"

	"github.com/ianglennon/tierplan/internal/auth"
)

// TestBearerRateLimit: failed TierPlan bearer attempts are limited per client
// address by a limiter of their own (D-12, TOK-08).
func TestBearerRateLimit(t *testing.T) {
	s := newBearerServer(t, nil, nil)
	const path = "/api/fleet/summary"
	const addr = "[2001:db8:77::1]:40000"

	// unknownFrom sends a well-formed token no row matches from addr.
	unknownFrom := func(t *testing.T, addr string) int {
		t.Helper()
		raw, err := auth.NewToken(auth.PrefixPersonal, rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		return s.call(bearerCall{Path: path, Token: raw, Addr: addr}).Code
	}

	t.Run("eleventh failure is 429", func(t *testing.T) {
		for i := 1; i <= 10; i++ {
			if got := unknownFrom(t, addr); got != http.StatusUnauthorized {
				t.Fatalf("failure %d answered %d, want 401", i, got)
			}
		}
		raw, err := auth.NewToken(auth.PrefixPersonal, rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		rec := s.call(bearerCall{Path: path, Token: raw, Addr: addr})
		if rec.Code != http.StatusTooManyRequests {
			t.Fatalf("eleventh failure answered %d, want 429; body %s", rec.Code, rec.Body)
		}
		if got := problemTypeOf(rec.Body.Bytes()); got != "rate_limited" {
			t.Fatalf("problem type = %q, want rate_limited", got)
		}
		if got := rec.Header().Get("Retry-After"); got != "6" {
			t.Fatalf("Retry-After = %q, want 6", got)
		}
	})
}
