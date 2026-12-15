// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server_test

import (
	"crypto/rand"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/auth"
	"github.com/ianglennon/tierplan/internal/server/servertest"
)

// TestBearerRateLimit: failed TierPlan bearer attempts are limited per client
// address by a limiter of their own (D-12, TOK-08). Every subtest uses an address
// of its own, so none spends another's budget; the one clock is the injected token
// clock.
func TestBearerRateLimit(t *testing.T) {
	s := newBearerServer(t, nil, nil)
	const path = "/api/fleet/summary"

	// unknown sends a well-formed token no row matches from addr.
	unknown := func(t *testing.T, addr string) *httptest.ResponseRecorder {
		t.Helper()
		raw, err := auth.NewToken(auth.PrefixPersonal, rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		return s.call(bearerCall{Path: path, Token: raw, Addr: addr})
	}
	// fail sends n failures that must each be refused with 401.
	fail := func(t *testing.T, addr string, n int) {
		t.Helper()
		for i := 1; i <= n; i++ {
			if got := unknown(t, addr).Code; got != http.StatusUnauthorized {
				t.Fatalf("failure %d answered %d, want 401", i, got)
			}
		}
	}
	wantLimited := func(t *testing.T, rec *httptest.ResponseRecorder, retryAfter string) {
		t.Helper()
		if rec.Code != http.StatusTooManyRequests {
			t.Fatalf("answered %d, want 429; body %s", rec.Code, rec.Body)
		}
		if got := problemTypeOf(rec.Body.Bytes()); got != "rate_limited" {
			t.Fatalf("problem type = %q, want rate_limited", got)
		}
		if got := rec.Header().Get("Retry-After"); got != retryAfter {
			t.Fatalf("Retry-After = %q, want %q", got, retryAfter)
		}
	}

	t.Run("eleventh failure is 429", func(t *testing.T) {
		const addr = "[2001:db8:77::1]:40000"
		fail(t, addr, 10)
		wantLimited(t, unknown(t, addr), "6")
	})

	t.Run("refill", func(t *testing.T) {
		const addr = "[2001:db8:78::1]:40000"
		fail(t, addr, 10)
		wantLimited(t, unknown(t, addr), "6")
		s.clk.advance(6 * time.Second)
		fail(t, addr, 1)
		wantLimited(t, unknown(t, addr), "6")
	})

	t.Run("retry-after rounds up", func(t *testing.T) {
		const addr = "[2001:db8:79::1]:40000"
		fail(t, addr, 10)
		wantLimited(t, unknown(t, addr), "6")
		s.clk.advance(2500 * time.Millisecond)
		wantLimited(t, unknown(t, addr), "4")
		s.clk.advance(3499 * time.Millisecond)
		wantLimited(t, unknown(t, addr), "1")
	})

	t.Run("short marker spends", func(t *testing.T) {
		const addr = "[2001:db8:7a::1]:40000"
		for i := 1; i <= 10; i++ {
			if got := s.call(bearerCall{Path: path, Token: "tpu_", Addr: addr}).Code; got != http.StatusUnauthorized {
				t.Fatalf("bare marker %d answered %d, want 401", i, got)
			}
		}
		wantLimited(t, s.call(bearerCall{Path: path, Token: "tpu_", Addr: addr}), "6")
	})

	t.Run("owner disabled does not spend", func(t *testing.T) {
		const addr = "[2001:db8:7b::1]:40000"
		raw, _ := s.mint(servertest.ArchetypeDisabled, "off", nil)
		for i := 1; i <= 12; i++ {
			if got := s.call(bearerCall{Path: path, Token: raw, Addr: addr}).Code; got != http.StatusUnauthorized {
				t.Fatalf("disabled owner request %d answered %d, want 401", i, got)
			}
		}
		if got := unknown(t, addr).Code; got != http.StatusUnauthorized {
			t.Fatalf("an unknown token after the refusals answered %d, want 401", got)
		}
	})

	t.Run("success does not spend", func(t *testing.T) {
		const addr = "[2001:db8:7c::1]:40000"
		raw, _ := s.mint(servertest.ArchetypeViewerAll, "ok", nil)
		for i := 1; i <= 50; i++ {
			if got := s.call(bearerCall{Path: path, Token: raw, Addr: addr}).Code; got != http.StatusOK {
				t.Fatalf("request %d answered %d, want 200", i, got)
			}
		}
		fail(t, addr, 10)
	})

	t.Run("limited before lookup", func(t *testing.T) {
		const addr = "[2001:db8:7d::1]:40000"
		raw, _ := s.mint(servertest.ArchetypeViewerAll, "valid", nil)
		fail(t, addr, 10)
		wantLimited(t, s.call(bearerCall{Path: path, Token: raw, Addr: addr}), "6")
	})

	t.Run("login still works", func(t *testing.T) {
		const addr = "[2001:db8:7e::1]:40000"
		const password = "a-long-known-password-for-the-test"
		hash, err := auth.HashPassword(password)
		if err != nil {
			t.Fatal(err)
		}
		user := servertest.UserID(servertest.ArchetypeViewerAll)
		if _, err := s.srv.Store().Write.ExecContext(t.Context(),
			`UPDATE users SET password_hash = ? WHERE id = ?`, hash, user); err != nil {
			t.Fatal(err)
		}
		fail(t, addr, 10)
		wantLimited(t, unknown(t, addr), "6")
		rec := s.call(bearerCall{Method: http.MethodPost, Path: "/api/auth/login", Addr: addr,
			Body: `{"username":"` + user + `","password":"` + password + `"}`})
		if rec.Code != http.StatusOK {
			t.Fatalf("sign-in from the limited address answered %d, want 200; body %s", rec.Code, rec.Body)
		}
	})

	t.Run("other address unaffected", func(t *testing.T) {
		const limited = "[2001:db8:7f::1]:40000"
		fail(t, limited, 10)
		wantLimited(t, unknown(t, limited), "6")
		if got := unknown(t, "[2001:db8:80::1]:40000").Code; got != http.StatusUnauthorized {
			t.Fatalf("another address answered %d, want 401", got)
		}
	})
}
