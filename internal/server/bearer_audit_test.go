// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server_test

import (
	"encoding/json"
	"net/http"
	"regexp"
	"sync"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/server/servertest"
)

// auditRow is one audit row of a token action as the table holds it.
type auditRow struct {
	actorType, actorID, targetType, targetID, reason, result string
	details                                                  map[string]string
}

// auditRows returns the rows of one action, oldest first, after the refusal
// coalescer was flushed.
func (s *bearerServer) auditRows(action string) []auditRow {
	s.t.Helper()
	if err := s.srv.Refusals().Flush(s.t.Context()); err != nil {
		s.t.Fatal(err)
	}
	rows, err := s.srv.Store().Read.Query(`SELECT actor_type, actor_id, target_type, target_id, reason, result, details
FROM audit_log WHERE action = ? ORDER BY seq`, action)
	if err != nil {
		s.t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var out []auditRow
	for rows.Next() {
		var r auditRow
		var details string
		if err := rows.Scan(&r.actorType, &r.actorID, &r.targetType, &r.targetID, &r.reason, &r.result, &details); err != nil {
			s.t.Fatal(err)
		}
		if details != "" {
			if err := json.Unmarshal([]byte(details), &r.details); err != nil {
				s.t.Fatalf("details %q: %v", details, err)
			}
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		s.t.Fatal(err)
	}
	return out
}

// TestBearerAudit: a token's use is one coalesced audit row per token, address and
// hour, its expiry one row per token per process, and every refusal of a token
// names the credential, never with the secret (D-14, TOK-07).
func TestBearerAudit(t *testing.T) {
	const path = "/api/fleet/summary"

	t.Run("hundred uses, one row", func(t *testing.T) {
		s := newBearerServer(t, nil, nil)
		raw, id := s.mint(servertest.ArchetypeViewerAll, "audit-hundred", nil)
		for i := range 100 {
			if rec := s.call(bearerCall{Path: path, Token: raw, Addr: "192.0.2.10:40000"}); rec.Code != http.StatusOK {
				t.Fatalf("request %d: status = %d, want 200; body %s", i, rec.Code, rec.Body)
			}
		}
		rows := s.auditRows("token.used")
		if len(rows) != 1 {
			t.Fatalf("token.used rows = %d, want 1", len(rows))
		}
		r := rows[0]
		if r.actorType != "user" || r.actorID != s.ids[servertest.ArchetypeViewerAll] {
			t.Errorf("actor = %s %s, want the owner", r.actorType, r.actorID)
		}
		if r.targetType != "api_token" || r.targetID != id || r.result != "success" {
			t.Errorf("target = %s %s result %s, want api_token %s, success", r.targetType, r.targetID, r.result, id)
		}
		if r.details["credential_id"] != id || r.details["via"] != "bearer" {
			t.Errorf("details = %v, want credential_id %s and via bearer", r.details, id)
		}
	})

	// use sends one successful request of raw from addr.
	use := func(t *testing.T, s *bearerServer, raw, addr string) {
		t.Helper()
		if rec := s.call(bearerCall{Path: path, Token: raw, Addr: addr}); rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body %s", rec.Code, rec.Body)
		}
	}

	t.Run("new address writes at once", func(t *testing.T) {
		s := newBearerServer(t, nil, nil)
		raw, _ := s.mint(servertest.ArchetypeViewerAll, "audit-addr", nil)
		use(t, s, raw, "192.0.2.10:40000")
		use(t, s, raw, "192.0.2.10:40001")
		use(t, s, raw, "192.0.2.11:40000")
		if n := len(s.auditRows("token.used")); n != 2 {
			t.Fatalf("token.used rows = %d, want 2 (one per address)", n)
		}
	})

	t.Run("an hour later writes again", func(t *testing.T) {
		s := newBearerServer(t, nil, nil)
		raw, _ := s.mint(servertest.ArchetypeViewerAll, "audit-hour", nil)
		use(t, s, raw, "192.0.2.10:40000")
		s.clk.advance(59 * time.Minute)
		use(t, s, raw, "192.0.2.10:40000")
		if n := len(s.auditRows("token.used")); n != 1 {
			t.Fatalf("token.used rows inside the hour = %d, want 1", n)
		}
		s.clk.advance(time.Minute)
		use(t, s, raw, "192.0.2.10:40000")
		if n := len(s.auditRows("token.used")); n != 2 {
			t.Fatalf("token.used rows after the hour = %d, want 2", n)
		}
	})

	t.Run("same /64 shares a window", func(t *testing.T) {
		s := newBearerServer(t, nil, nil)
		raw, _ := s.mint(servertest.ArchetypeViewerAll, "audit-v6", nil)
		use(t, s, raw, "[2001:db8:5:5::1]:40000")
		use(t, s, raw, "[2001:db8:5:5:ffff::9]:40000")
		if n := len(s.auditRows("token.used")); n != 1 {
			t.Fatalf("token.used rows = %d, want 1 for one /64", n)
		}
		use(t, s, raw, "[2001:db8:5:6::1]:40000")
		if n := len(s.auditRows("token.used")); n != 2 {
			t.Fatalf("token.used rows = %d, want 2 after another /64", n)
		}
	})

	t.Run("expired once", func(t *testing.T) {
		s := newBearerServer(t, nil, nil)
		exp := s.clk.now().Add(time.Minute)
		raw, id := s.mint(servertest.ArchetypeViewerAll, "audit-expired", &exp)
		s.clk.advance(2 * time.Minute)
		for i := range 3 {
			if rec := s.call(bearerCall{Path: path, Token: raw}); rec.Code != http.StatusUnauthorized {
				t.Fatalf("request %d: status = %d, want 401; body %s", i, rec.Code, rec.Body)
			}
		}
		rows := s.auditRows("token.expired")
		if len(rows) != 1 {
			t.Fatalf("token.expired rows = %d, want 1", len(rows))
		}
		r := rows[0]
		if r.actorType != "system" || r.actorID != "system:api-tokens" {
			t.Errorf("actor = %s %s, want system system:api-tokens", r.actorType, r.actorID)
		}
		if r.targetType != "api_token" || r.targetID != id {
			t.Errorf("target = %s %s, want api_token %s", r.targetType, r.targetID, id)
		}
		if r.details["owner_id"] != s.ids[servertest.ArchetypeViewerAll] {
			t.Errorf("owner_id = %q, want the owner", r.details["owner_id"])
		}
		if r.details["credential_id"] != id || r.details["expires_at"] != exp.UTC().Format(time.RFC3339) {
			t.Errorf("details = %v, want credential_id %s and expires_at %s", r.details, id, exp.UTC().Format(time.RFC3339))
		}
	})

	t.Run("gate refusal is attributed", func(t *testing.T) {
		s := newBearerServer(t, nil, nil)
		raw, id := s.mint(servertest.ArchetypeOperatorA, "audit-gate", nil)
		rec := s.call(bearerCall{Method: http.MethodPost, Path: "/api/env/" + envA + "/containers/actions", Token: raw})
		if rec.Code != http.StatusForbidden || problemTypeOf(rec.Body.Bytes()) != "token_read_only" {
			t.Fatalf("status = %d, want 403 token_read_only; body %s", rec.Code, rec.Body)
		}
		rows := s.auditRows("permission.denied")
		if len(rows) != 1 {
			t.Fatalf("permission.denied rows = %d, want 1", len(rows))
		}
		if d := rows[0].details; d["via"] != "bearer" || d["credential_id"] != id {
			t.Errorf("details = %v, want via bearer and credential_id %s", d, id)
		}
		if rows[0].actorID != s.ids[servertest.ArchetypeOperatorA] {
			t.Errorf("actor = %s, want the owner", rows[0].actorID)
		}
	})

	t.Run("concurrent uses, one row", func(t *testing.T) {
		s := newBearerServer(t, nil, nil)
		raw, _ := s.mint(servertest.ArchetypeViewerAll, "audit-race", nil)
		var wg sync.WaitGroup
		codes := make([]int, 32)
		for i := range codes {
			wg.Add(1)
			go func() {
				defer wg.Done()
				codes[i] = s.call(bearerCall{Path: path, Token: raw, Addr: "192.0.2.77:40000"}).Code
			}()
		}
		wg.Wait()
		for i, c := range codes {
			if c != http.StatusOK {
				t.Fatalf("request %d: status = %d, want 200", i, c)
			}
		}
		if n := len(s.auditRows("token.used")); n != 1 {
			t.Fatalf("token.used rows = %d, want exactly 1", n)
		}
	})

	t.Run("no secret in any row", func(t *testing.T) {
		s := newBearerServer(t, nil, nil)
		raw, _ := s.mint(servertest.ArchetypeViewerAll, "audit-secret", nil)
		use(t, s, raw, "192.0.2.10:40000")
		exp := s.clk.now().Add(time.Minute)
		rawExp, _ := s.mint(servertest.ArchetypeViewerAll, "audit-secret-exp", &exp)
		s.clk.advance(2 * time.Minute)
		s.call(bearerCall{Path: path, Token: rawExp})
		s.call(bearerCall{Method: http.MethodPost, Path: "/api/env/" + envA + "/containers/actions", Token: raw})
		_ = s.auditRows("token.used")
		text := s.allAuditText()
		if text == "" {
			t.Fatal("no audit rows to scan")
		}
		if m := regexp.MustCompile(`tp[a-z]_[A-Za-z0-9_-]{49}`).FindString(text); m != "" {
			t.Fatal("an audit row holds a 53-character token value")
		}
	})
}
