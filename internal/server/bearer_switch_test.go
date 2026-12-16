// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server_test

import (
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/auth"
	"github.com/ianglennon/tierplan/internal/server/servertest"
)

// putSwitch sends the instance admin's PUT /api/settings/api-tokens with a session
// cookie and CSRF token, like the settings page does.
func (s *bearerServer) putSwitch(enabled bool) int {
	s.t.Helper()
	cookie, csrf := servertest.SessionFor(s.t, s.srv, s.ids[servertest.ArchetypeInstanceAdmin])
	body := `{"enabled":false}`
	if enabled {
		body = `{"enabled":true}`
	}
	return s.call(bearerCall{Method: http.MethodPut, Path: "/api/settings/api-tokens", Body: body, Cookie: cookie, CSRF: csrf}).Code
}

// TestBearerSwitch pins the server-wide switch (D-11, TADM-02): while it is off
// every token is refused first, with 403 api_tokens_disabled.
func TestBearerSwitch(t *testing.T) {
	s := newBearerServer(t, nil, nil)
	const path = "/api/fleet/summary"

	t.Run("off refuses every token", func(t *testing.T) {
		raw, _ := s.mint(servertest.ArchetypeViewerAll, "ci", nil)
		if rec := s.call(bearerCall{Path: path, Token: raw}); rec.Code != http.StatusOK {
			t.Fatalf("before: status = %d, want 200; body %s", rec.Code, rec.Body)
		}
		if got := s.putSwitch(false); got != http.StatusOK {
			t.Fatalf("PUT off answered %d, want 200", got)
		}
		rec := s.call(bearerCall{Path: path, Token: raw})
		if rec.Code != http.StatusForbidden {
			t.Fatalf("after: status = %d, want 403; body %s", rec.Code, rec.Body)
		}
		if got := problemTypeOf(rec.Body.Bytes()); got != "api_tokens_disabled" {
			t.Fatalf("problem type = %q, want api_tokens_disabled", got)
		}
	})
	t.Run("back on restores", func(t *testing.T) {
		raw, _ := s.mint(servertest.ArchetypeViewerAll, "restore", nil)
		s.putSwitch(false)
		if got := s.call(bearerCall{Path: path, Token: raw}).Code; got != http.StatusForbidden {
			t.Fatalf("off: %d, want 403", got)
		}
		if got := s.putSwitch(true); got != http.StatusOK {
			t.Fatalf("PUT on: %d", got)
		}
		if rec := s.call(bearerCall{Path: path, Token: raw}); rec.Code != http.StatusOK {
			t.Fatalf("on again: %d, want 200; body %s", rec.Code, rec.Body)
		}
	})

	t.Run("rows untouched", func(t *testing.T) {
		exp := s.clk.now().Add(time.Hour)
		s.mint(servertest.ArchetypeViewerAll, "plain", nil)
		s.mint(servertest.ArchetypeOperatorA, "expiring", &exp)
		_, revoked := s.mint(servertest.ArchetypeViewerAll, "revoked", nil)
		if _, err := s.srv.Store().Write.ExecContext(t.Context(), `UPDATE api_tokens SET revoked_at = ? WHERE id = ?`, s.clk.now().UnixNano(), revoked); err != nil {
			t.Fatal(err)
		}
		before := s.tokenRows()
		s.putSwitch(false)
		if got := s.tokenRows(); got != before {
			t.Fatalf("token rows changed when the switch went off:\nbefore %s\nafter  %s", before, got)
		}
		s.putSwitch(true)
		if got := s.tokenRows(); got != before {
			t.Fatalf("token rows changed when the switch came back on:\nbefore %s\nafter  %s", before, got)
		}
	})

	t.Run("off is audited", func(t *testing.T) {
		raw, _ := s.mint(servertest.ArchetypeViewerAll, "audited", nil)
		s.putSwitch(false)
		defer s.putSwitch(true)
		if rec := s.call(bearerCall{Path: path, Token: raw}); rec.Code != http.StatusForbidden {
			t.Fatalf("off: %d, want 403", rec.Code)
		}
		row := s.refusalRow()
		if row.reason != "api_tokens_disabled" || row.actorType != "anonymous" {
			t.Fatalf("newest denial = reason %q actor %q, want api_tokens_disabled by an anonymous actor", row.reason, row.actorType)
		}
		if strings.Contains(s.allAuditText(), raw) {
			t.Fatal("an audit row holds the token")
		}
	})

	t.Run("off does not spend", func(t *testing.T) {
		const addr = "[2001:db8:90::1]:40000"
		raw, _ := s.mint(servertest.ArchetypeViewerAll, "nospend", nil)
		s.putSwitch(false)
		for i := 1; i <= 15; i++ {
			if got := s.call(bearerCall{Path: path, Token: raw, Addr: addr}).Code; got != http.StatusForbidden {
				t.Fatalf("refusal %d answered %d, want 403", i, got)
			}
		}
		s.putSwitch(true)
		if rec := s.call(bearerCall{Path: path, Token: raw, Addr: addr}); rec.Code != http.StatusOK {
			t.Fatalf("after on, the same address answered %d, want 200 (the refusals spent nothing); body %s", rec.Code, rec.Body)
		}
	})

	t.Run("no token can change the switch", func(t *testing.T) {
		raw, _ := s.mint(servertest.ArchetypeInstanceAdmin, "admin-token", nil)
		if rec := s.call(bearerCall{Path: "/api/settings/api-tokens", Token: raw}); rec.Code != http.StatusForbidden {
			t.Fatalf("GET with a token: %d, want 403; body %s", rec.Code, rec.Body)
		}
		before := s.switchStored()
		for _, body := range []string{`{"enabled":false}`, `{"enabled":true}`} {
			rec := s.call(bearerCall{Method: http.MethodPut, Path: "/api/settings/api-tokens", Token: raw, Body: body})
			if rec.Code != http.StatusForbidden {
				t.Fatalf("PUT %s with a token: %d, want 403; body %s", body, rec.Code, rec.Body)
			}
		}
		if got := s.switchStored(); got != before || !s.srv.Instance().APITokensEnabled() {
			t.Fatalf("the switch moved: stored %q was %q, enabled %v", got, before, s.srv.Instance().APITokensEnabled())
		}
	})

	t.Run("locked by env", func(t *testing.T) {
		s := newBearerServer(t, map[string]string{"TIERPLAN_API_TOKENS": "off"}, nil)
		raw, _ := s.mint(servertest.ArchetypeViewerAll, "locked", nil)
		if rec := s.call(bearerCall{Path: "/api/fleet/summary", Token: raw}); rec.Code != http.StatusForbidden || problemTypeOf(rec.Body.Bytes()) != "api_tokens_disabled" {
			t.Fatalf("locked off: %d %s, want 403 api_tokens_disabled", rec.Code, rec.Body)
		}
		cookie, csrf := servertest.SessionFor(t, s.srv, s.ids[servertest.ArchetypeInstanceAdmin])
		for _, body := range []string{`{"enabled":true}`, `{"enabled":false}`} {
			rec := s.call(bearerCall{Method: http.MethodPut, Path: "/api/settings/api-tokens", Body: body, Cookie: cookie, CSRF: csrf})
			if rec.Code != http.StatusConflict || problemTypeOf(rec.Body.Bytes()) != "api_tokens_locked" {
				t.Fatalf("PUT %s while locked: %d %s, want 409 api_tokens_locked", body, rec.Code, rec.Body)
			}
		}
		if got := s.switchStored(); got != "" {
			t.Fatalf("a locked PUT stored %q", got)
		}
	})
}

// tokenRows is name, expires_at and revoked_at of every token row, in a fixed order.
func (s *bearerServer) tokenRows() string {
	s.t.Helper()
	rows, err := s.srv.Store().Read.Query(`SELECT id, name, coalesce(expires_at, -1), coalesce(revoked_at, -1), hash FROM api_tokens ORDER BY id`)
	if err != nil {
		s.t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var b strings.Builder
	for rows.Next() {
		var id, name string
		var exp, rev int64
		var hash []byte
		if err := rows.Scan(&id, &name, &exp, &rev, &hash); err != nil {
			s.t.Fatal(err)
		}
		fmt.Fprintf(&b, "%s|%s|%d|%d|%x\n", id, name, exp, rev, hash)
	}
	if err := rows.Err(); err != nil {
		s.t.Fatal(err)
	}
	return b.String()
}

// switchStored is the stored value of the switch, "" when no row exists.
func (s *bearerServer) switchStored() string {
	s.t.Helper()
	var v string
	err := s.srv.Store().Read.QueryRow(`SELECT value FROM settings WHERE key = 'api_tokens_enabled'`).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return ""
	}
	if err != nil {
		s.t.Fatal(err)
	}
	return v
}

// TestBearerCheckOrder pins the order of the bearer path (TSCP-06): the query-string
// guard (400), the switch (403), the rate-limit peek (429), shape and lookup (401),
// then the token gate. A session cookie is never affected by the switch.
func TestBearerCheckOrder(t *testing.T) {
	s := newBearerServer(t, nil, nil)
	const path = "/api/fleet/summary"
	invalid := func() string {
		raw, err := auth.NewToken(auth.PrefixPersonal, rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	// exhaust spends the ten failures of addr while the switch is on.
	exhaust := func(addr string) {
		for i := 1; i <= 10; i++ {
			if got := s.call(bearerCall{Path: path, Token: invalid(), Addr: addr}).Code; got != http.StatusUnauthorized {
				t.Fatalf("failure %d answered %d, want 401", i, got)
			}
		}
	}

	t.Run("query guard before the switch", func(t *testing.T) {
		s.putSwitch(false)
		defer s.putSwitch(true)
		rec := s.call(bearerCall{Path: path + "?access_token=" + invalid(), Token: invalid()})
		if rec.Code != http.StatusBadRequest || problemTypeOf(rec.Body.Bytes()) != "token_in_query" {
			t.Fatalf("%d %s, want 400 token_in_query", rec.Code, rec.Body)
		}
	})

	t.Run("switch before the rate limit", func(t *testing.T) {
		const addr = "[2001:db8:91::1]:40000"
		exhaust(addr)
		s.putSwitch(false)
		defer s.putSwitch(true)
		rec := s.call(bearerCall{Path: path, Token: invalid(), Addr: addr})
		if rec.Code != http.StatusForbidden || problemTypeOf(rec.Body.Bytes()) != "api_tokens_disabled" {
			t.Fatalf("%d %s, want 403 api_tokens_disabled on an exhausted address", rec.Code, rec.Body)
		}
	})

	t.Run("rate limit before lookup", func(t *testing.T) {
		const addr = "[2001:db8:92::1]:40000"
		raw, _ := s.mint(servertest.ArchetypeViewerAll, "valid", nil)
		exhaust(addr)
		if rec := s.call(bearerCall{Path: path, Token: raw, Addr: addr}); rec.Code != http.StatusTooManyRequests {
			t.Fatalf("a valid token from an exhausted address: %d, want 429; body %s", rec.Code, rec.Body)
		}
	})

	t.Run("lookup before the token gate", func(t *testing.T) {
		if rec := s.call(bearerCall{Path: path, Token: invalid()}); rec.Code != http.StatusUnauthorized {
			t.Fatalf("an unknown token: %d, want 401", rec.Code)
		}
		raw, _ := s.mint(servertest.ArchetypeOperatorA, "read", nil)
		rec := s.call(bearerCall{Method: http.MethodPost, Path: "/api/env/" + envA + "/containers/actions", Token: raw})
		if rec.Code != http.StatusForbidden || problemTypeOf(rec.Body.Bytes()) != "token_read_only" {
			t.Fatalf("a read token on a write route: %d %s, want 403 token_read_only", rec.Code, rec.Body)
		}
	})

	t.Run("a session cookie is not affected by the switch", func(t *testing.T) {
		s.putSwitch(false)
		defer s.putSwitch(true)
		rec := s.call(bearerCall{Path: "/api/me", Cookie: s.cookieFor(servertest.ArchetypeInstanceAdmin)})
		if rec.Code != http.StatusOK {
			t.Fatalf("a cookie with the switch off: %d, want 200; body %s", rec.Code, rec.Body)
		}
	})
}
